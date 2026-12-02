package fbhttp

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/asdine/storm/v3"
	"github.com/spf13/afero"

	"github.com/filebrowser/filebrowser/v2/diskcache"
	"github.com/filebrowser/filebrowser/v2/settings"
	"github.com/filebrowser/filebrowser/v2/storage/bolt"
	"github.com/filebrowser/filebrowser/v2/users"
)

// barrierFs wraps the user's filesystem and synchronizes the suffix-allocation
// phase of two concurrent moves. Stats of the destination itself block at a
// shared barrier until both requests are simultaneously probing the destination
// state; every other call (and stats after the barrier opened) passes through.
// Both goroutines therefore reach the "find a free suffix, then move" window
// at the same instant: the old uncoordinated code derived the identical suffix
// for both and one move clobbered the other.
type barrierFs struct {
	afero.Fs
	mu      sync.Mutex
	target  string
	armed   bool
	entered int
	enter   chan struct{}
	release chan struct{}
}

func newBarrierFs(base afero.Fs, target string) *barrierFs {
	return &barrierFs{
		Fs:      base,
		target:  target,
		enter:   make(chan struct{}, 2),
		release: make(chan struct{}),
	}
}

// arm opens the barrier for exactly two participating destination stats.
func (b *barrierFs) arm() {
	b.mu.Lock()
	b.armed = true
	b.entered = 0
	b.enter = make(chan struct{}, 2)
	b.release = make(chan struct{})
	b.mu.Unlock()
}

func (b *barrierFs) Stat(name string) (os.FileInfo, error) {
	b.mu.Lock()
	participate := b.armed && b.entered < 2 && filepath.ToSlash(name) == b.target
	if participate {
		b.entered++
		b.mu.Unlock()
		b.enter <- struct{}{}
		<-b.release
	} else {
		b.mu.Unlock()
	}
	return b.Fs.Stat(name)
}

// waitForBoth blocks until both requests have reached the barrier, then
// releases them simultaneously and disarms the barrier so later stats (inside
// the locked section) never block.
func (b *barrierFs) waitForBoth() {
	<-b.enter
	<-b.enter
	b.mu.Lock()
	b.armed = false
	b.mu.Unlock()
	close(b.release)
}

// Regression for the rename=true suffix-allocation race: two concurrent moves
// targeting an already-existing destination must both land on distinct,
// non-overwriting paths. The original target and both source contents must all
// remain retrievable from three different paths, and no source may be lost.
func TestResourcePatchRenameBarrierNoOverwrite(t *testing.T) {
	root := t.TempDir()
	userScope := filepath.Join(root, "user")
	if err := os.MkdirAll(userScope, 0o755); err != nil {
		t.Fatal(err)
	}

	// The pre-existing destination and two distinct sources moving onto it.
	if err := os.WriteFile(filepath.Join(userScope, "target.txt"), []byte("original-target"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(userScope, "alpha.txt"), []byte("content-alpha"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(userScope, "beta.txt"), []byte("content-beta"), 0o644); err != nil {
		t.Fatal(err)
	}

	key := []byte("test-signing-key")
	perm := users.Permissions{Create: true, Modify: true, Rename: true}

	db, err := storm.Open(filepath.Join(t.TempDir(), "db"))
	if err != nil {
		t.Fatalf("failed to open db: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	st, err := bolt.NewStorage(db)
	if err != nil {
		t.Fatalf("failed to get storage: %v", err)
	}
	if err := st.Users.Save(&users.User{Username: "u", Password: "pw", Perm: perm}); err != nil {
		t.Fatal(err)
	}
	if err := st.Settings.Save(&settings.Settings{Key: key}); err != nil {
		t.Fatal(err)
	}

	barrier := newBarrierFs(afero.NewBasePathFs(afero.NewOsFs(), userScope), "/target.txt")
	st.Users = &customFSUser{Store: st.Users, fs: barrier}
	signed := signToken(t, perm, key)
	handler := handle(resourcePatchHandler(diskcache.NewNoOp()), "", st, &settings.Server{})

	moveRequest := func(src string) *httptest.ResponseRecorder {
		req, _ := http.NewRequest(http.MethodPatch, "/"+src, http.NoBody)
		q := req.URL.Query()
		q.Set("action", "rename")
		q.Set("destination", "/target.txt")
		q.Set("rename", "true")
		req.URL.RawQuery = q.Encode()
		req.Header.Set("X-Auth", signed)
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		return rec
	}

	barrier.arm()
	var wg sync.WaitGroup
	wg.Add(2)
	var recAlpha, recBeta *httptest.ResponseRecorder
	go func() { defer wg.Done(); recAlpha = moveRequest("alpha.txt") }()
	go func() { defer wg.Done(); recBeta = moveRequest("beta.txt") }()

	barrier.waitForBoth()
	wg.Wait()

	for name, rec := range map[string]*httptest.ResponseRecorder{"alpha": recAlpha, "beta": recBeta} {
		if rec.Code != http.StatusOK {
			t.Fatalf("%s move failed: status=%d body=%q", name, rec.Code, rec.Body.String())
		}
	}

	// Three distinct paths must exist: the untouched target plus one suffixed
	// destination per source. Which goroutine wins which suffix is scheduling
	// dependent, so compare the contents as a set rather than pinning names.
	want := map[string]bool{
		"original-target": true,
		"content-alpha":   true,
		"content-beta":    true,
	}
	paths := []string{"target.txt", "target(1).txt", "target(2).txt"}
	gotContents := make(map[string]bool, len(paths))
	for _, name := range paths {
		data, err := os.ReadFile(filepath.Join(userScope, name))
		if err != nil {
			t.Fatalf("expected %s to exist: %v", name, err)
		}
		gotContents[string(data)] = true
	}
	for content := range want {
		if !gotContents[content] {
			t.Fatalf("content %q not retrievable from the three destination paths; got %v", content, gotContents)
		}
	}
	if len(gotContents) != len(want) {
		t.Fatalf("expected %d distinct contents (no clobbering), got %d: %v", len(want), len(gotContents), gotContents)
	}

	// No source may be lost: both sources moved away (their old paths are gone).
	for _, src := range []string{"alpha.txt", "beta.txt"} {
		if _, err := os.Stat(filepath.Join(userScope, src)); !os.IsNotExist(err) {
			t.Fatalf("source %s should have been moved away, stat err=%v", src, err)
		}
	}

	// Exactly the three expected entries — no clobbering, no extra suffixes.
	entries, err := os.ReadDir(userScope)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != len(want) {
		names := make([]string, 0, len(entries))
		for _, e := range entries {
			names = append(names, e.Name())
		}
		t.Fatalf("expected %d entries, got %d: %v", len(want), len(entries), names)
	}
}
