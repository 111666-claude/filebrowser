package fbhttp

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"

	"github.com/filebrowser/filebrowser/v2/settings"
	"github.com/filebrowser/filebrowser/v2/users"
)

// signTokenFor signs a token for an explicit user ID, which the shared signToken
// helper does not allow (it always signs user 1).
func signTokenFor(t *testing.T, id uint, perm users.Permissions, key []byte) string {
	t.Helper()
	claims := &authToken{
		User: userInfo{ID: id, Username: "user", Perm: perm},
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

// TestRetentionAdminLifecycle exercises the administrator endpoints: an admin
// places a timed lock, the lock appears in the listing, a second placement
// extends rather than stacks, a non-admin is refused, and an early release
// unlocks the path and leaves an audit record naming the actor.
func TestRetentionAdminLifecycle(t *testing.T) {
	freezeClock(t, retentionNow)

	userScope := filepath.Join(t.TempDir(), "user")
	if err := mkdirAllWithFile(userScope, "quarterly/2026/jan.xlsx"); err != nil {
		t.Fatal(err)
	}

	key := []byte("test-signing-key")
	st := scopedUserStorage(t, userScope, retentionPerm, key)
	// Add an administrator as user ID 2; user 1 stays the regular writer.
	if err := st.Users.Save(&users.User{
		Username: "admin",
		Password: "pw",
		Perm:     users.Permissions{Admin: true},
	}); err != nil {
		t.Fatal(err)
	}

	adminToken := signTokenFor(t, 2, users.Permissions{Admin: true}, key)
	userToken := signTokenFor(t, 1, retentionPerm, key)
	s := &settings.Server{}

	post := func(body, token string) *httptest.ResponseRecorder {
		req, _ := http.NewRequest(http.MethodPost, "/api/retention", strings.NewReader(body))
		req.Header.Set("X-Auth", token)
		rec := httptest.NewRecorder()
		handle(retentionPostHandler, "", st, s).ServeHTTP(rec, req)
		return rec
	}
	list := func(token string) *httptest.ResponseRecorder {
		req, _ := http.NewRequest(http.MethodGet, "/api/retention", http.NoBody)
		req.Header.Set("X-Auth", token)
		rec := httptest.NewRecorder()
		handle(retentionListHandler, "", st, s).ServeHTTP(rec, req)
		return rec
	}
	del := func(id, token string) *httptest.ResponseRecorder {
		req, _ := http.NewRequest(http.MethodDelete, "/api/retention/"+id, http.NoBody)
		req.Header.Set("X-Auth", token)
		rec := httptest.NewRecorder()
		handle(retentionDeleteHandler, "/api/retention", st, s).ServeHTTP(rec, req)
		return rec
	}
	lockedWrite := func() *httptest.ResponseRecorder {
		return send(http.MethodPut, "/quarterly/2026/jan.xlsx", "changed", userToken, resourcePutHandler, st, s)
	}

	t.Run("admin places a timed lock and writes are then refused", func(t *testing.T) {
		body, _ := json.Marshal(map[string]interface{}{
			"userID":    1,
			"path":      "/quarterly/2026",
			"expiresAt": retentionNow.Add(24 * time.Hour).UTC().Format(time.RFC3339),
			"reason":    "quarter close",
		})
		rec := post(string(body), adminToken)
		if rec.Code != http.StatusOK {
			t.Fatalf("POST = %d body=%q", rec.Code, rec.Body.String())
		}

		var lock settings.RetentionLock
		if err := json.Unmarshal(rec.Body.Bytes(), &lock); err != nil {
			t.Fatal(err)
		}
		if lock.Path != "/quarterly/2026" || lock.UserID != 1 || lock.CreatedBy != "admin" {
			t.Fatalf("unexpected lock %+v", lock)
		}
		if rec := lockedWrite(); rec.Code != http.StatusLocked {
			t.Fatalf("write after admin lock = %d; want 423 (body %q)", rec.Code, rec.Body.String())
		}

		bodyList := list(adminToken).Body.String()
		if !strings.Contains(bodyList, lock.ID) {
			t.Fatalf("lock %q missing from listing %q", lock.ID, bodyList)
		}
	})

	t.Run("placing again extends rather than stacks", func(t *testing.T) {
		body, _ := json.Marshal(map[string]interface{}{
			"userID":    1,
			"path":      "/quarterly/2026",
			"expiresAt": retentionNow.Add(48 * time.Hour).UTC().Format(time.RFC3339),
		})
		if rec := post(string(body), adminToken); rec.Code != http.StatusOK {
			t.Fatalf("extend = %d body=%q", rec.Code, rec.Body.String())
		}

		var res retentionResponse
		if err := json.Unmarshal(list(adminToken).Body.Bytes(), &res); err != nil {
			t.Fatal(err)
		}
		if len(res.Locks) != 1 {
			t.Fatalf("expected one lock after extension, got %d", len(res.Locks))
		}
		if last := res.Events[len(res.Events)-1]; last.Action != "extend" {
			t.Fatalf("expected an extend audit event, got %q", last.Action)
		}
	})

	t.Run("a malformed expiry is rejected rather than read as never", func(t *testing.T) {
		body, _ := json.Marshal(map[string]interface{}{
			"userID": 1, "path": "/quarterly", "expiresAt": "not-a-time",
		})
		if rec := post(string(body), adminToken); rec.Code != http.StatusBadRequest {
			t.Fatalf("malformed expiry = %d; want 400 (body %q)", rec.Code, rec.Body.String())
		}
	})

	t.Run("a missing target path is refused", func(t *testing.T) {
		body, _ := json.Marshal(map[string]interface{}{"userID": 1, "path": "/quarterly/nope"})
		if rec := post(string(body), adminToken); rec.Code != http.StatusNotFound {
			t.Fatalf("nonexistent path = %d; want 404 (body %q)", rec.Code, rec.Body.String())
		}
	})

	t.Run("non-admin cannot lock or unlock", func(t *testing.T) {
		body, _ := json.Marshal(map[string]interface{}{"userID": 1, "path": "/quarterly"})
		if rec := post(string(body), userToken); rec.Code != http.StatusForbidden {
			t.Fatalf("non-admin POST = %d; want 403", rec.Code)
		}
		var res retentionResponse
		if err := json.Unmarshal(list(adminToken).Body.Bytes(), &res); err != nil || len(res.Locks) != 1 {
			t.Fatalf("could not read lock id: %v", err)
		}
		if rec := del(res.Locks[0].ID, userToken); rec.Code != http.StatusForbidden {
			t.Fatalf("non-admin DELETE = %d; want 403", rec.Code)
		}
	})

	t.Run("admin early release is audited and unlocks the path", func(t *testing.T) {
		var res retentionResponse
		if err := json.Unmarshal(list(adminToken).Body.Bytes(), &res); err != nil {
			t.Fatal(err)
		}
		if len(res.Locks) != 1 {
			t.Fatalf("expected one lock, got %d", len(res.Locks))
		}
		lockID := res.Locks[0].ID
		if rec := del(lockID, adminToken); rec.Code != http.StatusNoContent {
			t.Fatalf("DELETE = %d body=%q", rec.Code, rec.Body.String())
		}

		var after retentionResponse
		if err := json.Unmarshal(list(adminToken).Body.Bytes(), &after); err != nil {
			t.Fatal(err)
		}
		if len(after.Locks) != 0 {
			t.Fatalf("lock still present after release: %+v", after.Locks)
		}
		last := after.Events[len(after.Events)-1]
		if last.Action != "unlock" || !last.Early || last.ActorUsername != "admin" || last.LockID != lockID {
			t.Fatalf("early release not audited correctly: %+v", last)
		}
		if rec := lockedWrite(); rec.Code != http.StatusOK {
			t.Fatalf("write after release = %d; want 200 (body %q)", rec.Code, rec.Body.String())
		}
	})
}

func mkdirAllWithFile(root, rel string) error {
	p := filepath.Join(root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		return err
	}
	return os.WriteFile(p, []byte("original"), 0o644)
}
