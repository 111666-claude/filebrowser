package fbhttp

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/asdine/storm/v3"
	"github.com/golang-jwt/jwt/v5"
	"github.com/gorilla/mux"
	"github.com/spf13/afero"

	"github.com/filebrowser/filebrowser/v2/delegate"
	"github.com/filebrowser/filebrowser/v2/diskcache"
	"github.com/filebrowser/filebrowser/v2/rules"
	"github.com/filebrowser/filebrowser/v2/settings"
	"github.com/filebrowser/filebrowser/v2/storage"
	"github.com/filebrowser/filebrowser/v2/storage/bolt"
	"github.com/filebrowser/filebrowser/v2/users"
)

// TestDelegatedWrite verifies member-level write delegation end to end: two
// users share one project root with sibling directories /alpha and /beta, the
// owner delegates /alpha to the member, and the member's actual writable paths
// are checked through delegation, symlink and alias attempts, a rule change on
// the delegator, a directory move, and a revocation.
func TestDelegatedWrite(t *testing.T) {
	scope := t.TempDir()
	mustMkdir(t, filepath.Join(scope, "alpha"))
	mustMkdir(t, filepath.Join(scope, "beta"))
	mustWrite(t, filepath.Join(scope, "alpha", "existing.txt"), "old")
	mustWrite(t, filepath.Join(scope, "beta", "secret.txt"), "beta-secret")

	// A symlink inside the delegated subtree pointing at the sibling directory
	// (inside the shared scope but outside the delegation), and one pointing
	// outside the shared scope entirely.
	outside := t.TempDir()
	if err := os.Symlink(filepath.Join(scope, "beta"), filepath.Join(scope, "alpha", "betalink")); err != nil {
		t.Skipf("cannot create symlink: %v", err)
	}
	if err := os.Symlink(outside, filepath.Join(scope, "alpha", "outlink")); err != nil {
		t.Skipf("cannot create symlink: %v", err)
	}

	key := []byte("delegation-test-key")
	st := newDelegationStorage(t, scope, key)

	ownerToken := signTokenAs(t, 1, "owner", ownerPerms(), key)
	memberToken := signTokenAs(t, 2, "member", users.Permissions{Download: true}, key)

	do := func(token, method, target string, body string, q map[string]string) *httptest.ResponseRecorder {
		t.Helper()
		var req *http.Request
		var err error
		if body != "" {
			req, err = http.NewRequest(method, target, strings.NewReader(body))
		} else {
			req, err = http.NewRequest(method, target, http.NoBody)
		}
		if err != nil {
			t.Fatalf("failed to build request: %v", err)
		}
		if len(q) > 0 {
			vals := req.URL.Query()
			for k, v := range q {
				vals.Set(k, v)
			}
			req.URL.RawQuery = vals.Encode()
		}
		req.Header.Set("X-Auth", token)

		var handler http.Handler
		switch {
		case strings.HasPrefix(target, "/api/delegations") && method == http.MethodGet:
			handler = handle(delegationListHandler, "", st, &settings.Server{})
		case strings.HasPrefix(target, "/api/delegations") && method == http.MethodPost:
			handler = handle(delegationPostHandler, "", st, &settings.Server{})
		case strings.HasPrefix(target, "/api/delegations") && method == http.MethodDelete:
			req = mux.SetURLVars(req, map[string]string{"id": strings.TrimPrefix(target, "/api/delegations/")})
			handler = handle(delegationDeleteHandler, "", st, &settings.Server{})
		case method == http.MethodPost:
			handler = handle(resourcePostHandler(diskcache.NewNoOp()), "/api/resources", st, &settings.Server{})
		case method == http.MethodPut:
			handler = handle(resourcePutHandler, "/api/resources", st, &settings.Server{})
		case method == http.MethodPatch:
			handler = handle(resourcePatchHandler(diskcache.NewNoOp()), "/api/resources", st, &settings.Server{})
		case method == http.MethodDelete:
			handler = handle(resourceDeleteHandler(diskcache.NewNoOp()), "/api/resources", st, &settings.Server{})
		default:
			t.Fatalf("unsupported method %s", method)
		}

		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		return rec
	}

	wantStatus := func(rec *httptest.ResponseRecorder, want int, what string) {
		t.Helper()
		if rec.Code != want {
			t.Fatalf("%s: got status %d, want %d (body=%q)", what, rec.Code, want, rec.Body.String())
		}
	}

	var delegationID uint

	t.Run("member cannot delegate without managing the directory", func(t *testing.T) {
		rec := do(memberToken, http.MethodPost, "/api/delegations", `{"path":"/beta","userID":1}`, nil)
		wantStatus(rec, http.StatusForbidden, "member creating delegation")
	})

	t.Run("owner cannot delegate a missing directory or the root", func(t *testing.T) {
		rec := do(ownerToken, http.MethodPost, "/api/delegations", `{"path":"/nope","userID":2}`, nil)
		wantStatus(rec, http.StatusNotFound, "delegating missing directory")
		rec = do(ownerToken, http.MethodPost, "/api/delegations", `{"path":"/","userID":2}`, nil)
		wantStatus(rec, http.StatusBadRequest, "delegating the root")
	})

	t.Run("owner delegates /alpha to member", func(t *testing.T) {
		rec := do(ownerToken, http.MethodPost, "/api/delegations", `{"path":"/alpha","userID":2}`, nil)
		wantStatus(rec, http.StatusOK, "owner creating delegation")

		var del delegate.Delegation
		if err := json.Unmarshal(rec.Body.Bytes(), &del); err != nil {
			t.Fatalf("failed to decode delegation: %v", err)
		}
		if del.ID == 0 || del.OwnerID != 1 || del.UserID != 2 || del.Path != "/alpha" {
			t.Fatalf("unexpected delegation: %+v", del)
		}
		delegationID = del.ID

		rec = do(memberToken, http.MethodGet, "/api/delegations", "", nil)
		wantStatus(rec, http.StatusOK, "member listing delegations")
		if !strings.Contains(rec.Body.String(), `"path":"/alpha"`) {
			t.Fatalf("member delegation list missing /alpha: %s", rec.Body.String())
		}
	})

	t.Run("member can create and modify inside /alpha", func(t *testing.T) {
		rec := do(memberToken, http.MethodPost, "/api/resources/alpha/notes.txt", "hello", nil)
		wantStatus(rec, http.StatusOK, "member creating file in /alpha")
		if data, err := os.ReadFile(filepath.Join(scope, "alpha", "notes.txt")); err != nil || string(data) != "hello" {
			t.Fatalf("file not written inside /alpha: data=%q err=%v", data, err)
		}

		rec = do(memberToken, http.MethodPut, "/api/resources/alpha/existing.txt", "new", nil)
		wantStatus(rec, http.StatusOK, "member modifying file in /alpha")
		if data, _ := os.ReadFile(filepath.Join(scope, "alpha", "existing.txt")); string(data) != "new" {
			t.Fatalf("file not modified inside /alpha: %q", data)
		}

		rec = do(memberToken, http.MethodPost, "/api/resources/alpha/subdir/", "", nil)
		wantStatus(rec, http.StatusOK, "member creating directory in /alpha")
	})

	t.Run("member cannot write sibling /beta", func(t *testing.T) {
		rec := do(memberToken, http.MethodPost, "/api/resources/beta/x.txt", "x", nil)
		wantStatus(rec, http.StatusForbidden, "member creating in /beta")
		rec = do(memberToken, http.MethodPut, "/api/resources/beta/secret.txt", "changed", nil)
		wantStatus(rec, http.StatusForbidden, "member modifying in /beta")
		if data, _ := os.ReadFile(filepath.Join(scope, "beta", "secret.txt")); string(data) != "beta-secret" {
			t.Fatalf("sibling file was modified: %q", data)
		}
	})

	t.Run("member cannot delete even inside /alpha", func(t *testing.T) {
		rec := do(memberToken, http.MethodDelete, "/api/resources/alpha/notes.txt", "", nil)
		wantStatus(rec, http.StatusForbidden, "member deleting in /alpha")
	})

	t.Run("member copy and rename stay inside the subtree", func(t *testing.T) {
		rec := do(memberToken, http.MethodPatch, "/api/resources/alpha/notes.txt", "", map[string]string{
			"action": "copy", "destination": "/alpha/copy.txt",
		})
		wantStatus(rec, http.StatusOK, "member copying inside /alpha")

		rec = do(memberToken, http.MethodPatch, "/api/resources/alpha/copy.txt", "", map[string]string{
			"action": "rename", "destination": "/alpha/renamed.txt",
		})
		wantStatus(rec, http.StatusOK, "member renaming inside /alpha")

		rec = do(memberToken, http.MethodPatch, "/api/resources/alpha/notes.txt", "", map[string]string{
			"action": "copy", "destination": "/beta/copy.txt",
		})
		wantStatus(rec, http.StatusForbidden, "member copying out to /beta")

		rec = do(memberToken, http.MethodPatch, "/api/resources/alpha/renamed.txt", "", map[string]string{
			"action": "rename", "destination": "/beta/renamed.txt",
		})
		wantStatus(rec, http.StatusForbidden, "member renaming out to /beta")

		if _, err := os.Stat(filepath.Join(scope, "beta", "copy.txt")); !os.IsNotExist(err) {
			t.Fatalf("copy escaped into /beta")
		}
		if _, err := os.Stat(filepath.Join(scope, "beta", "renamed.txt")); !os.IsNotExist(err) {
			t.Fatalf("rename escaped into /beta")
		}
	})

	t.Run("symlinks cannot carry the write outside the subtree", func(t *testing.T) {
		rec := do(memberToken, http.MethodPost, "/api/resources/alpha/betalink/pwn.txt", "pwn", nil)
		wantStatus(rec, http.StatusForbidden, "write through symlink to sibling")
		if _, err := os.Stat(filepath.Join(scope, "beta", "pwn.txt")); !os.IsNotExist(err) {
			t.Fatalf("write escaped through symlink into /beta")
		}

		rec = do(memberToken, http.MethodPost, "/api/resources/alpha/outlink/pwn.txt", "pwn", nil)
		wantStatus(rec, http.StatusForbidden, "write through symlink out of scope")
		if _, err := os.Stat(filepath.Join(outside, "pwn.txt")); !os.IsNotExist(err) {
			t.Fatalf("write escaped through symlink out of the shared root")
		}
	})

	t.Run("path aliases cannot carry the write outside the subtree", func(t *testing.T) {
		rec := do(memberToken, http.MethodPost, "/api/resources/alpha/../beta/alias.txt", "alias", nil)
		wantStatus(rec, http.StatusForbidden, "write through .. alias")
		if _, err := os.Stat(filepath.Join(scope, "beta", "alias.txt")); !os.IsNotExist(err) {
			t.Fatalf("write escaped through path alias into /beta")
		}
	})

	t.Run("rule change on the delegator is re-evaluated immediately", func(t *testing.T) {
		owner, err := st.Users.Get("", false, uint(1))
		if err != nil {
			t.Fatalf("failed to load owner: %v", err)
		}
		owner.Rules = []rules.Rule{{Allow: false, Path: "/alpha"}}
		if err := st.Users.Update(owner, "Rules"); err != nil {
			t.Fatalf("failed to update owner rules: %v", err)
		}

		rec := do(memberToken, http.MethodPost, "/api/resources/alpha/blocked.txt", "no", nil)
		wantStatus(rec, http.StatusForbidden, "write after delegator lost the path")

		owner.Rules = []rules.Rule{}
		if err := st.Users.Update(owner, "Rules"); err != nil {
			t.Fatalf("failed to clear owner rules: %v", err)
		}
		rec = do(memberToken, http.MethodPost, "/api/resources/alpha/blocked.txt", "yes", nil)
		wantStatus(rec, http.StatusOK, "write after delegator regained the path")
	})

	t.Run("moving the directory is re-evaluated immediately", func(t *testing.T) {
		rec := do(ownerToken, http.MethodPatch, "/api/resources/alpha", "", map[string]string{
			"action": "rename", "destination": "/alpha-moved",
		})
		wantStatus(rec, http.StatusOK, "owner moving /alpha")

		// The grant does not follow the directory to its new location...
		rec = do(memberToken, http.MethodPost, "/api/resources/alpha-moved/x.txt", "x", nil)
		wantStatus(rec, http.StatusForbidden, "write to moved directory")
		// ...and the recorded path no longer exists, so it is inert there too.
		rec = do(memberToken, http.MethodPost, "/api/resources/alpha/x.txt", "x", nil)
		wantStatus(rec, http.StatusForbidden, "write to vacated path")

		rec = do(ownerToken, http.MethodPatch, "/api/resources/alpha-moved", "", map[string]string{
			"action": "rename", "destination": "/alpha",
		})
		wantStatus(rec, http.StatusOK, "owner moving /alpha back")

		rec = do(memberToken, http.MethodPost, "/api/resources/alpha/back.txt", "back", nil)
		wantStatus(rec, http.StatusOK, "write after directory returned")
	})

	t.Run("revocation takes effect immediately", func(t *testing.T) {
		rec := do(memberToken, http.MethodDelete, "/api/delegations/"+itoa(delegationID), "", nil)
		wantStatus(rec, http.StatusForbidden, "member revoking someone else's delegation")

		rec = do(ownerToken, http.MethodDelete, "/api/delegations/"+itoa(delegationID), "", nil)
		wantStatus(rec, http.StatusNoContent, "owner revoking the delegation")

		rec = do(memberToken, http.MethodPost, "/api/resources/alpha/gone.txt", "gone", nil)
		wantStatus(rec, http.StatusForbidden, "write after revocation")

		rec = do(memberToken, http.MethodGet, "/api/delegations", "", nil)
		wantStatus(rec, http.StatusOK, "member listing after revocation")
		if strings.Contains(rec.Body.String(), `"path"`) {
			t.Fatalf("delegation still listed after revocation: %s", rec.Body.String())
		}
	})

	t.Run("owner's own permissions are unchanged", func(t *testing.T) {
		rec := do(ownerToken, http.MethodPost, "/api/resources/beta/owner.txt", "owner", nil)
		wantStatus(rec, http.StatusOK, "owner writing to /beta without a delegation")
	})
}

func ownerPerms() users.Permissions {
	return users.Permissions{
		Create: true, Rename: true, Modify: true,
		Delete: true, Share: true, Download: true,
	}
}

// newDelegationStorage builds a storage whose users (owner ID 1 with full
// permissions, member ID 2 read-only) share the same on-disk scope, wrapped in
// a symlink-confining ScopedFs exactly as in production.
func newDelegationStorage(t *testing.T, scope string, key []byte) *storage.Storage {
	t.Helper()
	db, err := storm.Open(filepath.Join(t.TempDir(), "db"))
	if err != nil {
		t.Fatalf("failed to open db: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })

	st, err := bolt.NewStorage(db)
	if err != nil {
		t.Fatalf("failed to get storage: %v", err)
	}
	if err := st.Users.Save(&users.User{Username: "owner", Password: "pw", Perm: ownerPerms()}); err != nil {
		t.Fatalf("failed to save owner: %v", err)
	}
	if err := st.Users.Save(&users.User{Username: "member", Password: "pw", Perm: users.Permissions{Download: true}}); err != nil {
		t.Fatalf("failed to save member: %v", err)
	}
	if err := st.Settings.Save(&settings.Settings{Key: key}); err != nil {
		t.Fatalf("failed to save settings: %v", err)
	}
	st.Users = &customFSUser{
		Store: st.Users,
		fs:    afero.NewBasePathFs(afero.NewOsFs(), scope),
	}
	return st
}

func signTokenAs(t *testing.T, id uint, username string, perm users.Permissions, key []byte) string {
	t.Helper()
	claims := &authToken{
		User: userInfo{ID: id, Username: username, Perm: perm},
		RegisteredClaims: jwt.RegisteredClaims{
			IssuedAt:  jwt.NewNumericDate(time.Now().Add(-time.Minute)),
			ExpiresAt: jwt.NewNumericDate(time.Now().Add(time.Hour)),
		},
	}
	signed, err := jwt.NewWithClaims(jwt.SigningMethodHS256, claims).SignedString(key)
	if err != nil {
		t.Fatalf("failed to sign token: %v", err)
	}
	return signed
}

func mustMkdir(t *testing.T, path string) {
	t.Helper()
	if err := os.MkdirAll(path, 0o755); err != nil {
		t.Fatalf("failed to create %s: %v", path, err)
	}
}

func mustWrite(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatalf("failed to write %s: %v", path, err)
	}
}

func itoa(id uint) string {
	return strconv.FormatUint(uint64(id), 10)
}
