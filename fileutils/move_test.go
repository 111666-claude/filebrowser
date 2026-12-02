package fileutils

import (
	"errors"
	"io/fs"
	"os"
	"strings"
	"testing"

	"github.com/spf13/afero"
)

// renameFailingFs makes Rename fail with an EXDEV-like error when the source
// lives under /cross (simulating another volume), while same-directory renames
// used by the fallback's temp-file swap still succeed — exactly the real
// semantics: the initial cross-device rename fails, the later local rename of
// the completed temp copy does not. Every other call is delegated unchanged.
type renameFailingFs struct {
	afero.Fs
}

// errCrossDevice stands in for syscall.EXDEV so the test does not depend on a
// platform-specific errno value.
var errCrossDevice = errors.New("cross-device link not permitted")

func (f *renameFailingFs) Rename(oldname, newname string) error {
	if strings.HasPrefix(oldname, "/cross/") || oldname == "/cross" {
		return &os.LinkError{Op: "rename", Err: errCrossDevice}
	}
	return f.Fs.Rename(oldname, newname)
}

// TestMoveFileNoOverwriteRefusesExistingDst is the direct primitive-level
// guarantee the HTTP retry loop relies on: an existing dst is never replaced
// and the source stays in place.
func TestMoveFileNoOverwriteRefusesExistingDst(t *testing.T) {
	afs := afero.NewMemMapFs()
	if err := afero.WriteFile(afs, "/a.txt", []byte("a"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := afero.WriteFile(afs, "/b.txt", []byte("b"), 0o644); err != nil {
		t.Fatal(err)
	}

	err := MoveFileNoOverwrite(afs, "/a.txt", "/b.txt", 0o644, 0o755)
	if !errors.Is(err, os.ErrExist) {
		t.Fatalf("expected os.ErrExist, got %v", err)
	}

	if data, err := afero.ReadFile(afs, "/b.txt"); err != nil || string(data) != "b" {
		t.Fatalf("destination content changed: %q, err=%v", string(data), err)
	}
	if data, err := afero.ReadFile(afs, "/a.txt"); err != nil || string(data) != "a" {
		t.Fatalf("source must survive a refused move: %q, err=%v", string(data), err)
	}
}

// TestMoveFileFallbackDoesNotTruncateExistingDst drives the cross-device
// fallback (Rename from /cross always fails) against an existing destination.
// The fallback writes to a temp sibling first, so the existing dst must keep
// its full contents even though the move ultimately fails.
func TestMoveFileFallbackDoesNotTruncateExistingDst(t *testing.T) {
	mem := afero.NewMemMapFs()
	if err := afero.WriteFile(mem, "/cross/a.txt", []byte("source-bytes"), 0o644); err != nil {
		t.Fatal(err)
	}
	original := []byte("destination-bytes-that-must-survive")
	if err := afero.WriteFile(mem, "/b.txt", original, 0o644); err != nil {
		t.Fatal(err)
	}
	afs := &renameFailingFs{Fs: mem}

	err := MoveFileNoOverwrite(afs, "/cross/a.txt", "/b.txt", 0o644, 0o755)
	if !errors.Is(err, os.ErrExist) {
		t.Fatalf("expected os.ErrExist from fallback, got %v", err)
	}

	got, err := afero.ReadFile(afs, "/b.txt")
	if err != nil {
		t.Fatalf("destination vanished: %v", err)
	}
	if string(got) != string(original) {
		t.Fatalf("existing destination was truncated/overwritten: got %q", string(got))
	}
	if data, err := afero.ReadFile(afs, "/cross/a.txt"); err != nil || string(data) != "source-bytes" {
		t.Fatalf("source must survive a failed fallback move: %q, err=%v", string(data), err)
	}

	// No temp leftovers may remain in the destination directory.
	entries, err := afero.ReadDir(afs, "/")
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".") && strings.Contains(e.Name(), ".tmp-") {
			t.Fatalf("temporary copy left behind: %s", e.Name())
		}
	}
}

// TestMoveFileFallbackSucceedsWithoutTouchingDst proves the fallback still
// completes a legitimate move to a free destination and removes the source.
func TestMoveFileFallbackSucceedsWithoutTouchingDst(t *testing.T) {
	mem := afero.NewMemMapFs()
	if err := afero.WriteFile(mem, "/cross/a.txt", []byte("payload"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := afero.WriteFile(mem, "/b.txt", []byte("keep"), 0o644); err != nil {
		t.Fatal(err)
	}
	afs := &renameFailingFs{Fs: mem}

	if err := MoveFileNoOverwrite(afs, "/cross/a.txt", "/c.txt", 0o644, 0o755); err != nil {
		t.Fatalf("fallback move to a free path failed: %v", err)
	}
	if data, err := afero.ReadFile(afs, "/c.txt"); err != nil || string(data) != "payload" {
		t.Fatalf("moved content wrong: %q, err=%v", string(data), err)
	}
	if _, err := afs.Stat("/cross/a.txt"); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("source not removed after fallback move, stat err=%v", err)
	}
	if data, err := afero.ReadFile(afs, "/b.txt"); err != nil || string(data) != "keep" {
		t.Fatalf("unrelated destination changed: %q, err=%v", string(data), err)
	}
}

// TestMoveFileNoOverwriteFallbackFailureKeepsSource simulates a copy failure
// on the no-overwrite fallback path: the source must survive and no partial
// temp file may be left behind.
func TestMoveFileNoOverwriteFallbackFailureKeepsSource(t *testing.T) {
	mem := afero.NewMemMapFs()
	if err := afero.WriteFile(mem, "/cross/a.txt", []byte("payload"), 0o644); err != nil {
		t.Fatal(err)
	}
	// A free destination: the move reaches the copy step, which then fails
	// because the source cannot be opened.
	afs := &failingOpenFs{Fs: &renameFailingFs{Fs: mem}, failOpen: "/cross/a.txt"}

	err := MoveFileNoOverwrite(afs, "/cross/a.txt", "/c.txt", 0o644, 0o755)
	if err == nil {
		t.Fatal("expected the fallback copy to fail")
	}
	if data, rerr := afero.ReadFile(mem, "/cross/a.txt"); rerr != nil || string(data) != "payload" {
		t.Fatalf("source lost on failed move: %q, err=%v", string(data), rerr)
	}
	if _, rerr := mem.Stat("/c.txt"); !os.IsNotExist(rerr) {
		t.Fatalf("destination must not be created on a failed move, stat err=%v", rerr)
	}
	entries, rerr := afero.ReadDir(mem, "/")
	if rerr != nil {
		t.Fatal(rerr)
	}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".") && strings.Contains(e.Name(), ".tmp-") {
			t.Fatalf("temporary copy left behind after failure: %s", e.Name())
		}
	}
}

// TestMoveFileKeepsOverwriteSemantics guards the override path: MoveFile still
// replaces an existing destination (the caller explicitly asked for it), while
// the no-overwrite variant does not. This pins the two APIs apart.
func TestMoveFileKeepsOverwriteSemantics(t *testing.T) {
	mem := afero.NewMemMapFs()
	if err := afero.WriteFile(mem, "/a.txt", []byte("new"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := afero.WriteFile(mem, "/b.txt", []byte("old"), 0o644); err != nil {
		t.Fatal(err)
	}

	if err := MoveFile(mem, "/a.txt", "/b.txt", 0o644, 0o755); err != nil {
		t.Fatalf("overwriting move failed: %v", err)
	}
	if data, err := afero.ReadFile(mem, "/b.txt"); err != nil || string(data) != "new" {
		t.Fatalf("MoveFile must keep replacing dst, got %q err=%v", string(data), err)
	}
}

// TestMoveFileNoOverwriteMovesDirectory ensures the temp-path fallback also
// handles directory sources without truncating anything.
func TestMoveFileNoOverwriteMovesDirectory(t *testing.T) {
	mem := afero.NewMemMapFs()
	if err := mem.MkdirAll("/cross/srcdir/sub", 0o755); err != nil {
		t.Fatal(err)
	}
	if err := afero.WriteFile(mem, "/cross/srcdir/f.txt", []byte("dir-payload"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := afero.WriteFile(mem, "/cross/srcdir/sub/g.txt", []byte("nested"), 0o644); err != nil {
		t.Fatal(err)
	}
	afs := &renameFailingFs{Fs: mem}

	if err := MoveFileNoOverwrite(afs, "/cross/srcdir", "/dstdir", 0o644, 0o755); err != nil {
		t.Fatalf("directory fallback move failed: %v", err)
	}
	if data, err := afero.ReadFile(afs, "/dstdir/f.txt"); err != nil || string(data) != "dir-payload" {
		t.Fatalf("directory contents not moved: %q, err=%v", string(data), err)
	}
	if data, err := afero.ReadFile(afs, "/dstdir/sub/g.txt"); err != nil || string(data) != "nested" {
		t.Fatalf("nested contents not moved: %q, err=%v", string(data), err)
	}
	if _, err := afs.Stat("/cross/srcdir"); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("source directory not removed, stat err=%v", err)
	}
}
