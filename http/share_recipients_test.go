package fbhttp

import (
	"archive/zip"
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/asdine/storm/v3"
	"github.com/spf13/afero"
	"golang.org/x/crypto/bcrypt"

	"github.com/filebrowser/filebrowser/v2/settings"
	"github.com/filebrowser/filebrowser/v2/share"
	"github.com/filebrowser/filebrowser/v2/storage"
	"github.com/filebrowser/filebrowser/v2/storage/bolt"
	"github.com/filebrowser/filebrowser/v2/users"
)

// recipientTestEnv wires a real bolt storage and an on-disk file tree into the
// HTTP handlers, mirroring production as closely as the existing public-share
// tests do.
type recipientTestEnv struct {
	t        *testing.T
	st       *storage.Storage
	key      []byte
	root     string
	owner    *users.User
	alice    *users.User
	bob      *users.User
	carol    *users.User
	admin    *users.User
	passHash string
}

func newRecipientTestEnv(t *testing.T) *recipientTestEnv {
	t.Helper()

	root := t.TempDir()
	for _, p := range []string{"proj", ""} {
		if err := os.MkdirAll(filepath.Join(root, p), 0o755); err != nil {
			t.Fatalf("mkdir %q: %v", p, err)
		}
	}
	files := map[string]string{
		"proj/report.txt": "project report body\n",
		"proj/notes.txt":  "project notes body\n",
		"single.txt":      "single file body\n",
		"legacy.txt":      "legacy public body\n",
		"open.txt":        "open share body\n",
	}
	for name, content := range files {
		if err := os.WriteFile(filepath.Join(root, name), []byte(content), 0o644); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
	}

	db, err := storm.Open(filepath.Join(t.TempDir(), "db"))
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })

	st, err := bolt.NewStorage(db)
	if err != nil {
		t.Fatalf("new storage: %v", err)
	}

	key := []byte("recipient-test-signing-key")
	if err := st.Settings.Save(&settings.Settings{Key: key}); err != nil {
		t.Fatalf("save settings: %v", err)
	}

	ownerPerm := users.Permissions{Share: true, Download: true}
	adminPerm := users.Permissions{Admin: true, Share: true, Download: true}

	owner := &users.User{Username: "owner", Password: "pw", Perm: ownerPerm}
	alice := &users.User{Username: "alice", Password: "pw", Perm: ownerPerm}
	bob := &users.User{Username: "bob", Password: "pw"}
	carol := &users.User{Username: "carol", Password: "pw", Disabled: true}
	admin := &users.User{Username: "admin", Password: "pw", Perm: adminPerm}
	for _, u := range []*users.User{owner, alice, bob, carol, admin} {
		if err := st.Users.Save(u); err != nil {
			t.Fatalf("save user %s: %v", u.Username, err)
		}
	}

	// Serve the test's on-disk root as every user's filesystem, exactly like
	// customFSUser does in the other HTTP tests.
	st.Users = &customFSUser{
		Store: st.Users,
		fs:    afero.NewBasePathFs(afero.NewOsFs(), root),
	}

	passHash, err := bcrypt.GenerateFromPassword([]byte("share-pass"), bcrypt.DefaultCost)
	if err != nil {
		t.Fatalf("hash share password: %v", err)
	}

	env := &recipientTestEnv{
		t: t, st: st, key: key, root: root,
		owner: owner, alice: alice, bob: bob, carol: carol, admin: admin,
		passHash: string(passHash),
	}

	env.saveShares()
	return env
}

func (e *recipientTestEnv) saveShares() {
	e.t.Helper()
	links := []*share.Link{
		{
			Hash: "rdir", Path: "/proj", UserID: e.owner.ID,
			PasswordHash: e.passHash, Token: "rdir-token",
			RecipientRestricted: true, Recipients: []uint{e.alice.ID},
		},
		{
			Hash: "rfile", Path: "/single.txt", UserID: e.owner.ID,
			PasswordHash: e.passHash, Token: "rfile-token",
			RecipientRestricted: true, Recipients: []uint{e.alice.ID},
		},
		{
			Hash: "legpw", Path: "/legacy.txt", UserID: e.owner.ID,
			PasswordHash: e.passHash, Token: "legpw-token",
		},
		{Hash: "legopen", Path: "/open.txt", UserID: e.owner.ID},
	}
	for _, l := range links {
		if err := e.st.Share.Save(l); err != nil {
			e.t.Fatalf("save share %s: %v", l.Hash, err)
		}
	}
}

func (e *recipientTestEnv) tokenFor(u *users.User) string {
	e.t.Helper()
	return signShareTestToken(e.t, u.ID, u.Username, u.Perm, e.key)
}

// public performs a request against one of the public share handlers with the
// share password pre-supplied (so the recipient decision is isolated). Pass a
// nil mutate to use the defaults.
func (e *recipientTestEnv) public(handler handleFunc, target string, mutate func(*http.Request)) *httptest.ResponseRecorder {
	e.t.Helper()
	req, err := http.NewRequest(http.MethodGet, target, nil)
	if err != nil {
		e.t.Fatalf("new request %q: %v", target, err)
	}
	req.Header.Set("X-SHARE-PASSWORD", "share-pass")
	if mutate != nil {
		mutate(req)
	}
	rec := httptest.NewRecorder()
	handle(handler, "", e.st, &settings.Server{}).ServeHTTP(rec, req)
	return rec
}

func authHeader(token string) func(*http.Request) {
	return func(r *http.Request) { r.Header.Set("X-Auth", token) }
}

func TestShareRecipientAllowlistHTTPMatrix(t *testing.T) {
	t.Parallel()

	env := newRecipientTestEnv(t)
	aliceToken := env.tokenFor(env.alice)
	bobToken := env.tokenFor(env.bob)

	// The four protected surfaces: directory listing, directory archive,
	// single-file metadata, single-file download.
	surfaces := []struct {
		name    string
		handler handleFunc
		target  string
	}{
		{"dir metadata", publicShareHandler, "rdir"},
		{"dir archive", publicDlHandler, "rdir/"},
		{"file metadata", publicShareHandler, "rfile"},
		{"file download", publicDlHandler, "rfile"},
	}

	t.Run("anonymous even with correct link password is rejected", func(t *testing.T) {
		for _, s := range surfaces {
			s := s
			t.Run(s.name, func(t *testing.T) {
				rec := env.public(s.handler, s.target, nil)
				if rec.Code != http.StatusUnauthorized {
					t.Fatalf("%s: anonymous with share password got %d, want 401; body=%s", s.name, rec.Code, rec.Body.String()[:min(200, rec.Body.Len())])
				}
			})
		}
	})

	t.Run("anonymous using share bypass token is still rejected", func(t *testing.T) {
		for _, tc := range []struct {
			name          string
			handler       handleFunc
			target, token string
		}{
			{"dir metadata", publicShareHandler, "rdir", "rdir-token"},
			{"dir archive", publicDlHandler, "rdir/", "rdir-token"},
			{"file metadata", publicShareHandler, "rfile", "rfile-token"},
			{"file download", publicDlHandler, "rfile", "rfile-token"},
		} {
			tc := tc
			t.Run(tc.name, func(t *testing.T) {
				rec := env.public(tc.handler, tc.target, func(r *http.Request) {
					r.Header.Del("X-SHARE-PASSWORD")
					q := r.URL.Query()
					q.Set("token", tc.token)
					r.URL.RawQuery = q.Encode()
				})
				if rec.Code != http.StatusUnauthorized {
					t.Fatalf("%s: got %d, want 401; body=%s", tc.name, rec.Code, rec.Body.String()[:min(200, rec.Body.Len())])
				}
			})
		}
	})

	t.Run("non-recipient bob is forbidden on every surface", func(t *testing.T) {
		for _, s := range surfaces {
			s := s
			t.Run(s.name, func(t *testing.T) {
				rec := env.public(s.handler, s.target, authHeader(bobToken))
				if rec.Code != http.StatusForbidden {
					t.Fatalf("%s: bob got %d, want 403; body=%s", s.name, rec.Code, rec.Body.String()[:min(200, rec.Body.Len())])
				}
			})
		}
	})

	t.Run("recipient alice is allowed on every surface", func(t *testing.T) {
		t.Run("dir metadata lists shared files", func(t *testing.T) {
			rec := env.public(publicShareHandler, "rdir", authHeader(aliceToken))
			if rec.Code != http.StatusOK {
				t.Fatalf("alice dir metadata: got %d, body=%s", rec.Code, rec.Body.String())
			}
			body := rec.Body.String()
			if !strings.Contains(body, "report.txt") || !strings.Contains(body, "notes.txt") {
				t.Fatalf("listing missing shared entries: %s", body)
			}
		})

		t.Run("dir archive is a zip containing both files", func(t *testing.T) {
			rec := env.public(publicDlHandler, "rdir/", authHeader(aliceToken))
			if rec.Code != http.StatusOK {
				t.Fatalf("alice dir archive: got %d, body=%s", rec.Code, rec.Body.String()[:500])
			}
			if !bytes.HasPrefix(rec.Body.Bytes(), []byte("PK")) {
				t.Fatalf("archive response is not a zip: %q", rec.Body.String()[:120])
			}
			zr, err := zip.NewReader(bytes.NewReader(rec.Body.Bytes()), int64(rec.Body.Len()))
			if err != nil {
				t.Fatalf("open zip: %v", err)
			}
			names := map[string]bool{}
			for _, f := range zr.File {
				names[filepath.Base(f.Name)] = true
			}
			if !names["report.txt"] || !names["notes.txt"] {
				t.Fatalf("zip entries %v do not include report.txt and notes.txt", names)
			}
		})

		t.Run("file metadata", func(t *testing.T) {
			rec := env.public(publicShareHandler, "rfile", authHeader(aliceToken))
			if rec.Code != http.StatusOK {
				t.Fatalf("alice file metadata: got %d, body=%s", rec.Code, rec.Body.String())
			}
			if !strings.Contains(rec.Body.String(), `"name":"single.txt"`) {
				t.Fatalf("unexpected file metadata: %s", rec.Body.String())
			}
		})

		t.Run("single file download returns content", func(t *testing.T) {
			rec := env.public(publicDlHandler, "rfile", authHeader(aliceToken))
			if rec.Code != http.StatusOK {
				t.Fatalf("alice file download: got %d, body=%s", rec.Code, rec.Body.String()[:500])
			}
			if got := rec.Body.String(); got != "single file body\n" {
				t.Fatalf("downloaded content = %q, want %q", got, "single file body\n")
			}
		})
	})

	t.Run("share password gate still applies to recipients", func(t *testing.T) {
		// A valid user token does not replace the share's own password.
		rec := env.public(publicDlHandler, "rfile", func(r *http.Request) {
			r.Header.Set("X-Auth", aliceToken)
			r.Header.Set("X-SHARE-PASSWORD", "wrong-password")
		})
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("wrong share password with recipient token: got %d, want 401", rec.Code)
		}
	})

	t.Run("valid share token plus recipient token authorizes", func(t *testing.T) {
		rec := env.public(publicDlHandler, "rfile", func(r *http.Request) {
			r.Header.Set("X-Auth", aliceToken)
			r.Header.Del("X-SHARE-PASSWORD")
			q := r.URL.Query()
			q.Set("token", "rfile-token")
			r.URL.RawQuery = q.Encode()
		})
		if rec.Code != http.StatusOK {
			t.Fatalf("share token + recipient token: got %d, body=%s", rec.Code, rec.Body.String()[:300])
		}
	})

	t.Run("legacy password share works exactly as before", func(t *testing.T) {
		rec := env.public(publicShareHandler, "legpw", nil) // correct password, anonymous
		if rec.Code != http.StatusOK {
			t.Fatalf("legacy pw metadata: got %d, body=%s", rec.Code, rec.Body.String())
		}
		dl := env.public(publicDlHandler, "legpw", nil)
		if dl.Code != http.StatusOK || dl.Body.String() != "legacy public body\n" {
			t.Fatalf("legacy pw download: code=%d body=%q", dl.Code, dl.Body.String())
		}

		// Without the password the old gate still denies anonymous access.
		denied := env.public(publicDlHandler, "legpw", func(r *http.Request) {
			r.Header.Del("X-SHARE-PASSWORD")
		})
		if denied.Code != http.StatusUnauthorized {
			t.Fatalf("legacy pw without password: got %d, want 401", denied.Code)
		}
	})

	t.Run("legacy open share stays anonymous", func(t *testing.T) {
		meta := env.public(publicShareHandler, "legopen", func(r *http.Request) {
			r.Header.Del("X-SHARE-PASSWORD")
		})
		if meta.Code != http.StatusOK {
			t.Fatalf("legacy open metadata: got %d, body=%s", meta.Code, meta.Body.String())
		}
		dl := env.public(publicDlHandler, "legopen", func(r *http.Request) {
			r.Header.Del("X-SHARE-PASSWORD")
		})
		if dl.Code != http.StatusOK || dl.Body.String() != "open share body\n" {
			t.Fatalf("legacy open download: code=%d body=%q", dl.Code, dl.Body.String())
		}
	})
}

func TestShareRecipientRevocationTakesEffectImmediately(t *testing.T) {
	t.Parallel()

	env := newRecipientTestEnv(t)
	adminToken := env.tokenFor(env.admin)
	aliceToken := env.tokenFor(env.alice)
	bobToken := env.tokenFor(env.bob)

	update := func(t *testing.T, token, body string) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(http.MethodPut, "/api/share/rdir", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Auth", token)
		rec := httptest.NewRecorder()
		handle(shareUpdateHandler, "/api/share", env.st, &settings.Server{}).ServeHTTP(rec, req)
		return rec
	}

	decodeResp := func(t *testing.T, rec *httptest.ResponseRecorder) shareResponse {
		t.Helper()
		var resp shareResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
			t.Fatalf("decode response %q: %v", rec.Body.String(), err)
		}
		return resp
	}

	// Baseline: alice is on the list and can read.
	before := env.public(publicDlHandler, "rdir/", authHeader(aliceToken))
	if before.Code != http.StatusOK {
		t.Fatalf("baseline alice archive: got %d", before.Code)
	}

	// The share owner (admin) replaces the list with alice explicitly.
	rec := update(t, adminToken, `{"recipients":[`+itoa(env.alice.ID)+`]}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("update list to alice: got %d body=%s", rec.Code, rec.Body.String())
	}
	resp := decodeResp(t, rec)
	if !resp.RecipientRestricted || len(resp.Recipients) != 1 || resp.Recipients[0] != env.alice.ID {
		t.Fatalf("unexpected update response: %#v", resp)
	}

	// Revoke everyone: an explicit empty list denies all accounts immediately,
	// on both the metadata and archive paths.
	rec = update(t, adminToken, `{"recipients":[]}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("revoke all: got %d body=%s", rec.Code, rec.Body.String())
	}
	if got := decodeResp(t, rec); !got.RecipientRestricted || len(got.Recipients) != 0 {
		t.Fatalf("empty list response = %#v", got)
	}
	revocationSurfaces := []struct {
		name    string
		handler handleFunc
		target  string
	}{
		{"metadata", publicShareHandler, "rdir"},
		{"archive", publicDlHandler, "rdir/"},
	}
	for _, s := range revocationSurfaces {
		if got := env.public(s.handler, s.target, authHeader(aliceToken)).Code; got != http.StatusForbidden {
			t.Errorf("after full revocation alice via %s %s: got %d, want 403", s.name, s.target, got)
		}
		if got := env.public(s.handler, s.target, authHeader(bobToken)).Code; got != http.StatusForbidden {
			t.Errorf("after empty list bob via %s %s: got %d, want 403", s.name, s.target, got)
		}
	}

	// Swap the list to bob only: the decision flips on the next request with
	// no restart or cache invalidation.
	rec = update(t, adminToken, `{"recipients":[`+itoa(env.bob.ID)+`]}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("swap to bob: got %d body=%s", rec.Code, rec.Body.String())
	}
	if got := env.public(publicShareHandler, "rdir", authHeader(aliceToken)).Code; got != http.StatusForbidden {
		t.Errorf("alice after swap: got %d want 403", got)
	}
	if got := env.public(publicDlHandler, "rdir/", authHeader(bobToken)).Code; got != http.StatusOK {
		t.Errorf("bob after swap: got %d want 200", got)
	}

	// Explicit null clears the restriction and restores legacy behavior: an
	// anonymous caller with the share password is allowed again.
	rec = update(t, adminToken, `{"recipients":null}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("clear restriction: got %d body=%s", rec.Code, rec.Body.String())
	}
	if got := decodeResp(t, rec); got.RecipientRestricted || len(got.Recipients) != 0 {
		t.Fatalf("cleared response = %#v", got)
	}
	anon := env.public(publicShareHandler, "rdir", nil)
	if anon.Code != http.StatusOK {
		t.Fatalf("legacy restored anonymous with password: got %d body=%s", anon.Code, anon.Body.String())
	}

	// A non-owner non-admin user may not change the list.
	rec = update(t, env.tokenFor(env.alice), `{"recipients":[`+itoa(env.alice.ID)+`]}`)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("non-owner update: got %d want 403 body=%s", rec.Code, rec.Body.String())
	}

	// The persisted link reflects the last successful save.
	stored, err := env.st.Share.GetByHash("rdir")
	if err != nil {
		t.Fatalf("reload share: %v", err)
	}
	if stored.RecipientRestricted || stored.Recipients != nil {
		t.Fatalf("stored share after clear = restricted=%v recipients=%v", stored.RecipientRestricted, stored.Recipients)
	}
}

func TestShareRecipientWriteValidation(t *testing.T) {
	t.Parallel()

	env := newRecipientTestEnv(t)
	adminToken := env.tokenFor(env.admin)

	postShare := func(t *testing.T, body string) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(http.MethodPost, "/single.txt", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Auth", adminToken)
		rec := httptest.NewRecorder()
		handle(sharePostHandler, "", env.st, &settings.Server{}).ServeHTTP(rec, req)
		return rec
	}

	t.Run("nonexistent recipient id rejected", func(t *testing.T) {
		rec := postShare(t, `{"recipients":[999999]}`)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("got %d, want 400; body=%s", rec.Code, rec.Body.String())
		}
	})

	t.Run("deactivated recipient rejected", func(t *testing.T) {
		rec := postShare(t, `{"recipients":[`+itoa(env.carol.ID)+`]}`)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("got %d, want 400; body=%s", rec.Code, rec.Body.String())
		}
	})

	t.Run("malformed recipients rejected", func(t *testing.T) {
		rec := postShare(t, `{"recipients":"alice"}`)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("got %d, want 400; body=%s", rec.Code, rec.Body.String())
		}
	})

	t.Run("duplicate ids de-duplicated and persisted", func(t *testing.T) {
		rec := postShare(t, `{"recipients":[`+itoa(env.alice.ID)+`,`+itoa(env.bob.ID)+`,`+itoa(env.alice.ID)+`]}`)
		if rec.Code != http.StatusOK {
			t.Fatalf("create: got %d body=%s", rec.Code, rec.Body.String())
		}
		var resp shareResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
			t.Fatalf("decode: %v", err)
		}
		want := []uint{env.alice.ID, env.bob.ID}
		if !resp.RecipientRestricted || !equalUintSlice(resp.Recipients, want) {
			t.Fatalf("response recipients=%v restricted=%v, want %v restricted=true", resp.Recipients, resp.RecipientRestricted, want)
		}
		stored, err := env.st.Share.GetByHash(resp.Hash)
		if err != nil {
			t.Fatalf("stored share: %v", err)
		}
		if !equalUintSlice(stored.Recipients, want) || !stored.RecipientRestricted {
			t.Fatalf("persisted recipients=%v restricted=%v", stored.Recipients, stored.RecipientRestricted)
		}
	})

	t.Run("explicit empty list creates deny-all share", func(t *testing.T) {
		rec := postShare(t, `{"recipients":[]}`)
		if rec.Code != http.StatusOK {
			t.Fatalf("create empty-list share: got %d body=%s", rec.Code, rec.Body.String())
		}
		var resp shareResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
			t.Fatalf("decode: %v", err)
		}
		if !resp.RecipientRestricted || len(resp.Recipients) != 0 {
			t.Fatalf("expected restricted empty list, got %#v", resp)
		}
		// No share password and no user token: the recipient gate must deny
		// anonymous access even though the link hash is known.
		pub := env.public(publicShareHandler, resp.Hash, func(r *http.Request) {
			r.Header.Del("X-SHARE-PASSWORD")
		})
		if pub.Code != http.StatusUnauthorized {
			t.Fatalf("empty-list share anonymous: got %d want 401; body=%s", pub.Code, pub.Body.String())
		}
	})

	t.Run("update rejects invalid ids without mutating list", func(t *testing.T) {
		update := func(body string) *httptest.ResponseRecorder {
			req := httptest.NewRequest(http.MethodPut, "/api/share/rfile", strings.NewReader(body))
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("X-Auth", adminToken)
			rec := httptest.NewRecorder()
			handle(shareUpdateHandler, "/api/share", env.st, &settings.Server{}).ServeHTTP(rec, req)
			return rec
		}

		for _, body := range []string{
			`{"recipients":[999999]}`,
			`{"recipients":[` + itoa(env.carol.ID) + `]}`,
			`{"recipients":{}}`,
			``,
		} {
			rec := update(body)
			if rec.Code != http.StatusBadRequest {
				t.Errorf("update with body %s: got %d want 400; body=%s", body, rec.Code, rec.Body.String())
			}
		}

		stored, err := env.st.Share.GetByHash("rfile")
		if err != nil {
			t.Fatalf("reload rfile: %v", err)
		}
		if !stored.RecipientRestricted || !equalUintSlice(stored.Recipients, []uint{env.alice.ID}) {
			t.Fatalf("rfile list mutated after failed validation: %#v", stored)
		}

		// The legitimate recipient still has access after the failed updates.
		rec := env.public(publicDlHandler, "rfile", authHeader(env.tokenFor(env.alice)))
		if rec.Code != http.StatusOK {
			t.Fatalf("alice access after failed updates: got %d", rec.Code)
		}
	})
}

func equalUintSlice(a, b []uint) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func itoa(n uint) string {
	return strconv.FormatUint(uint64(n), 10)
}
