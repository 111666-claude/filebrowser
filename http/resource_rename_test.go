package fbhttp

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/filebrowser/filebrowser/v2/diskcache"
	"github.com/filebrowser/filebrowser/v2/rules"
	"github.com/filebrowser/filebrowser/v2/settings"
	"github.com/filebrowser/filebrowser/v2/users"
)

// A single rename=true request against an occupied destination must move the
// source to a suffixed, non-overwriting path and leave the original target
// intact.
func TestResourcePatchRenameTrueUsesSuffixAndKeepsTarget(t *testing.T) {
	root := t.TempDir()
	userScope := filepath.Join(root, "user")
	if err := os.MkdirAll(userScope, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(userScope, "target.txt"), []byte("original"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(userScope, "src.txt"), []byte("moved"), 0o644); err != nil {
		t.Fatal(err)
	}

	key := []byte("test-signing-key")
	perm := users.Permissions{Create: true, Modify: true, Rename: true}
	st := scopedUserStorage(t, userScope, perm, key)
	signed := signToken(t, perm, key)

	req, _ := http.NewRequest(http.MethodPatch, "/src.txt", http.NoBody)
	q := req.URL.Query()
	q.Set("action", "rename")
	q.Set("destination", "/target.txt")
	q.Set("rename", "true")
	req.URL.RawQuery = q.Encode()
	req.Header.Set("X-Auth", signed)

	rec := httptest.NewRecorder()
	handle(resourcePatchHandler(diskcache.NewNoOp()), "", st, &settings.Server{}).ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d body=%q", rec.Code, rec.Body.String())
	}

	if data, err := os.ReadFile(filepath.Join(userScope, "target.txt")); err != nil || string(data) != "original" {
		t.Fatalf("original target changed: %q, err=%v", string(data), err)
	}
	if data, err := os.ReadFile(filepath.Join(userScope, "target(1).txt")); err != nil || string(data) != "moved" {
		t.Fatalf("source not found at suffixed path: %q, err=%v", string(data), err)
	}
	if _, err := os.Stat(filepath.Join(userScope, "src.txt")); !os.IsNotExist(err) {
		t.Fatalf("source should be gone, stat err=%v", err)
	}
}

// Rules must be evaluated against the runtime-allocated final path, not only
// the requested destination. A deny rule on the suffixed name blocks the move,
// proving the permission check follows the actual destination.
func TestResourcePatchRenameTrueRechecksRulesOnSuffixedPath(t *testing.T) {
	root := t.TempDir()
	userScope := filepath.Join(root, "user")
	if err := os.MkdirAll(userScope, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(userScope, "target.txt"), []byte("original"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(userScope, "src.txt"), []byte("moved"), 0o644); err != nil {
		t.Fatal(err)
	}

	key := []byte("test-signing-key")
	perm := users.Permissions{Create: true, Modify: true, Rename: true}
	st := scopedUserStorage(t, userScope, perm, key)
	// Deny the exact suffixed path the allocator is about to choose.
	if err := st.Settings.Save(&settings.Settings{
		Key:   key,
		Rules: []rules.Rule{{Path: "/target(1).txt", Allow: false}},
	}); err != nil {
		t.Fatal(err)
	}
	signed := signToken(t, perm, key)

	req, _ := http.NewRequest(http.MethodPatch, "/src.txt", http.NoBody)
	q := req.URL.Query()
	q.Set("action", "rename")
	q.Set("destination", "/target.txt")
	q.Set("rename", "true")
	req.URL.RawQuery = q.Encode()
	req.Header.Set("X-Auth", signed)

	rec := httptest.NewRecorder()
	handle(resourcePatchHandler(diskcache.NewNoOp()), "", st, &settings.Server{}).ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for a suffixed path denied by rules, got %d body=%q", rec.Code, rec.Body.String())
	}

	// The source must remain in place on the refused move.
	if data, err := os.ReadFile(filepath.Join(userScope, "src.txt")); err != nil || string(data) != "moved" {
		t.Fatalf("source lost on denied move: %q, err=%v", string(data), err)
	}
	if _, err := os.Stat(filepath.Join(userScope, "target(1).txt")); !os.IsNotExist(err) {
		t.Fatal("denied suffixed destination must not have been created")
	}
}

// A rename of a path onto itself is a no-op success and must keep the requested
// destination (no suffix is appended).
func TestResourcePatchRenameSamePathIsNoOp(t *testing.T) {
	root := t.TempDir()
	userScope := filepath.Join(root, "user")
	if err := os.MkdirAll(userScope, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(userScope, "same.txt"), []byte("keep"), 0o644); err != nil {
		t.Fatal(err)
	}

	key := []byte("test-signing-key")
	perm := users.Permissions{Create: true, Modify: true, Rename: true}
	st := scopedUserStorage(t, userScope, perm, key)
	signed := signToken(t, perm, key)

	req, _ := http.NewRequest(http.MethodPatch, "/same.txt", http.NoBody)
	q := req.URL.Query()
	q.Set("action", "rename")
	q.Set("destination", "/same.txt")
	q.Set("rename", "true")
	req.URL.RawQuery = q.Encode()
	req.Header.Set("X-Auth", signed)

	rec := httptest.NewRecorder()
	handle(resourcePatchHandler(diskcache.NewNoOp()), "", st, &settings.Server{}).ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 for same-path rename, got %d body=%q", rec.Code, rec.Body.String())
	}
	if data, err := os.ReadFile(filepath.Join(userScope, "same.txt")); err != nil || string(data) != "keep" {
		t.Fatalf("file changed on no-op rename: %q, err=%v", string(data), err)
	}
	if _, err := os.Stat(filepath.Join(userScope, "same(1).txt")); !os.IsNotExist(err) {
		t.Fatal("no suffix may be added for a same-path rename")
	}
}

// Without rename/override an occupied destination still yields 409 Conflict,
// preserving the pre-existing API behavior.
func TestResourcePatchRenameConflictWithoutFlag(t *testing.T) {
	root := t.TempDir()
	userScope := filepath.Join(root, "user")
	if err := os.MkdirAll(userScope, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(userScope, "target.txt"), []byte("original"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(userScope, "src.txt"), []byte("moved"), 0o644); err != nil {
		t.Fatal(err)
	}

	key := []byte("test-signing-key")
	perm := users.Permissions{Create: true, Modify: true, Rename: true}
	st := scopedUserStorage(t, userScope, perm, key)
	signed := signToken(t, perm, key)

	req, _ := http.NewRequest(http.MethodPatch, "/src.txt", http.NoBody)
	q := req.URL.Query()
	q.Set("action", "rename")
	q.Set("destination", "/target.txt")
	req.URL.RawQuery = q.Encode()
	req.Header.Set("X-Auth", signed)

	rec := httptest.NewRecorder()
	handle(resourcePatchHandler(diskcache.NewNoOp()), "", st, &settings.Server{}).ServeHTTP(rec, req)
	if rec.Code != http.StatusConflict {
		t.Fatalf("expected 409, got %d body=%q", rec.Code, rec.Body.String())
	}
	if data, err := os.ReadFile(filepath.Join(userScope, "src.txt")); err != nil || string(data) != "moved" {
		t.Fatalf("source lost on conflict: %q, err=%v", string(data), err)
	}
}
