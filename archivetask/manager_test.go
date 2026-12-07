package archivetask

import (
	"archive/zip"
	"bytes"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/spf13/afero"
)

func TestDedupKeyStable(t *testing.T) {
	entries := []Entry{
		{Source: "/a.txt", Name: "a.txt", Size: 1},
		{Source: "/b.txt", Name: "b.txt", Size: 2},
	}
	k1 := DedupKey(7, "zip", entries)
	k2 := DedupKey(7, "zip", append([]Entry(nil), entries...))
	if k1 != k2 {
		t.Fatal("identical manifests produced different dedup keys")
	}
	if k1 == DedupKey(8, "zip", entries) {
		t.Fatal("different users must have different keys")
	}
	if k1 == DedupKey(7, "zip", []Entry{{Source: "/a.txt", Name: "a.txt", Size: 99}}) {
		t.Fatal("different sizes must produce different keys")
	}
}

func TestSafeArchiveName(t *testing.T) {
	good := []string{"a.txt", "sub/b.txt", "dir/deep/file.log", ".._not_traversal.txt"}
	for _, name := range good {
		if !SafeArchiveName(name) {
			t.Errorf("expected %q to be safe", name)
		}
	}
	bad := []string{"", "/abs.txt", "../escape", "a/../../b", "back\\slash"}
	for _, name := range bad {
		if SafeArchiveName(name) {
			t.Errorf("expected %q to be rejected", name)
		}
	}
}

func newTestManager(t *testing.T, fsys afero.Fs, store Store, hook EntryHook) *Manager {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "arts")
	mgr, err := NewManager(Config{
		Store:         store,
		Dir:           dir,
		TTL:           time.Hour,
		SweepInterval: time.Hour,
		EntryHook:     hook,
		LoadUser: func(uint) (*FsUser, error) {
			return &FsUser{ID: 1, Download: true, Fs: fsys}, nil
		},
	})
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	t.Cleanup(func() { _ = mgr.Close() })
	return mgr
}

func waitTaskStatus(t *testing.T, mgr *Manager, id string, want Status) *Task {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	var last *Task
	for time.Now().Before(deadline) {
		tk, err := mgr.View(id)
		if err != nil {
			t.Fatalf("view %s: %v", id, err)
		}
		last = tk
		if tk.Status == want {
			return tk
		}
		if tk.Status == StatusFailed || tk.Status == StatusCanceled {
			t.Fatalf("task %s terminal %s: %s", id, tk.Status, tk.Error)
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("timeout waiting for %s; last=%+v", want, last)
	return last
}

func readClaimedZip(t *testing.T, mgr *Manager, id string) map[string]string {
	t.Helper()
	claimed, err := mgr.OpenForDownload(id, 1)
	if err != nil {
		t.Fatalf("OpenForDownload: %v", err)
	}
	defer claimed.File.Close()
	raw, err := io.ReadAll(claimed.File)
	if err != nil {
		t.Fatal(err)
	}
	zr, err := zip.NewReader(bytes.NewReader(raw), int64(len(raw)))
	if err != nil {
		t.Fatalf("zip: %v", err)
	}
	out := map[string]string{}
	for _, f := range zr.File {
		if f.Name[len(f.Name)-1] == '/' {
			continue
		}
		rc, err := f.Open()
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(rc)
		_ = rc.Close()
		out[f.Name] = string(b)
	}
	return out
}

func TestManagerBuildsZipFromFrozenManifest(t *testing.T) {
	root := t.TempDir()
	fsys := afero.NewBasePathFs(afero.NewOsFs(), root)
	if err := afero.WriteFile(fsys, "/a.txt", []byte("aaa"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := fsys.MkdirAll("/sub", 0o755); err != nil {
		t.Fatal(err)
	}
	if err := afero.WriteFile(fsys, "/sub/b.txt", []byte("bbb"), 0o644); err != nil {
		t.Fatal(err)
	}

	mgr := newTestManager(t, fsys, NewMemoryStore(), nil)
	entries := []Entry{
		{Source: "/a.txt", Name: "a.txt", Size: 3, ModTime: time.Now()},
		{Source: "/sub", Name: "sub", IsDir: true, Mode: uint32(os.ModeDir | 0o755), ModTime: time.Now()},
		{Source: "/sub/b.txt", Name: "sub/b.txt", Size: 3, ModTime: time.Now()},
	}
	task, deduped, err := mgr.Create(Spec{UserID: 1, Name: "out.zip", Entries: entries})
	if err != nil || deduped {
		t.Fatalf("Create: task=%v deduped=%v err=%v", task, deduped, err)
	}
	done := waitTaskStatus(t, mgr, task.ID, StatusSucceeded)
	if done.Processed != 3 {
		t.Fatalf("processed=%d want 3", done.Processed)
	}
	got := readClaimedZip(t, mgr, task.ID)
	if got["a.txt"] != "aaa" || got["sub/b.txt"] != "bbb" {
		t.Fatalf("zip contents: %v", got)
	}
	if _, err := os.Stat(mgr.ArtifactPath(task.ID)); err != nil {
		t.Fatalf("artifact missing: %v", err)
	}

	// Identical create dedups to the same task.
	again, deduped, err := mgr.Create(Spec{UserID: 1, Name: "out.zip", Entries: entries})
	if err != nil || !deduped || again.ID != task.ID {
		t.Fatalf("dedup Create: again=%v deduped=%v err=%v", again, deduped, err)
	}
}

func TestManagerMissingEntryFailsAndRetryReusesID(t *testing.T) {
	root := t.TempDir()
	fsys := afero.NewBasePathFs(afero.NewOsFs(), root)
	store := NewMemoryStore()
	mgr := newTestManager(t, fsys, store, nil)

	entries := []Entry{{Source: "/gone.txt", Name: "gone.txt", Size: 4, ModTime: time.Now()}}
	task, _, err := mgr.Create(Spec{UserID: 1, Name: "gone.zip", Entries: entries})
	if err != nil {
		t.Fatal(err)
	}
	failed := waitTaskStatus(t, mgr, task.ID, StatusFailed)
	if failed.Error == "" || !strings.Contains(failed.Error, "gone.txt") {
		t.Fatalf("failure error should name entry: %q", failed.Error)
	}
	if _, err := mgr.OpenForDownload(task.ID, 1); err != ErrNotReady {
		t.Fatalf("claim failed task: err=%v want ErrNotReady", err)
	}
	if _, err := os.Stat(mgr.ArtifactPath(task.ID)); !os.IsNotExist(err) {
		t.Fatalf("no artifact expected after failure, stat err=%v", err)
	}

	// The file appears (e.g. restored) and retry re-runs the SAME task id.
	if err := afero.WriteFile(fsys, "/gone.txt", []byte("back"), 0o644); err != nil {
		t.Fatal(err)
	}
	retried, err := mgr.Retry(task.ID, 1)
	if err != nil {
		t.Fatal(err)
	}
	if retried.ID != task.ID || retried.Attempt != 1 {
		t.Fatalf("retry id=%s attempt=%d", retried.ID, retried.Attempt)
	}
	waitTaskStatus(t, mgr, task.ID, StatusSucceeded)
	got := readClaimedZip(t, mgr, task.ID)
	if got["gone.txt"] != "back" {
		t.Fatalf("retried zip content=%q", got["gone.txt"])
	}
	matches, _ := filepath.Glob(filepath.Join(filepath.Dir(mgr.ArtifactPath(task.ID)), "*.zip"))
	if len(matches) != 1 {
		t.Fatalf("zip artifacts = %v, want exactly one", matches)
	}

	// Ownership enforcement.
	if _, err := mgr.OpenForDownload(task.ID, 2); err != ErrNotOwned {
		t.Fatalf("cross-user claim err=%v want ErrNotOwned", err)
	}
}
