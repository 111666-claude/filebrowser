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

	"github.com/asdine/storm/v3"
	"github.com/golang-jwt/jwt/v5"
	"github.com/spf13/afero"

	"github.com/filebrowser/filebrowser/v2/diskcache"
	"github.com/filebrowser/filebrowser/v2/lease"
	"github.com/filebrowser/filebrowser/v2/settings"
	"github.com/filebrowser/filebrowser/v2/storage"
	"github.com/filebrowser/filebrowser/v2/storage/bolt"
	"github.com/filebrowser/filebrowser/v2/users"
)

// twoUserCheckoutStorage builds a storage with two users sharing one physical
// scope but with distinct virtual paths, plus a lease store whose clock the
// caller can move. Sharing the scope is deliberate: it is what makes the on-disk
// lease key tie the two users' views of the same file together.
func twoUserCheckoutStorage(t *testing.T, root string, key []byte, clock *time.Time) *storage.Storage {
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

	perm := users.Permissions{Create: true, Modify: true, Delete: true, Rename: true, Download: true}
	for _, u := range []*users.User{
		{Username: "alice", Password: "pw", Perm: perm},
		{Username: "bob", Password: "pw", Perm: perm},
	} {
		if err := st.Users.Save(u); err != nil {
			t.Fatalf("failed to save %s: %v", u.Username, err)
		}
	}
	if err := st.Settings.Save(&settings.Settings{Key: key}); err != nil {
		t.Fatalf("failed to save settings: %v", err)
	}

	st.Users = &customFSUser{
		Store: st.Users,
		fs:    afero.NewBasePathFs(afero.NewOsFs(), root),
	}
	st.Leases.Now = func() time.Time { return *clock }
	return st
}

// tokenFor signs a session for the given user, so each request authenticates as
// a different person.
func tokenFor(t *testing.T, user *users.User, key []byte) string {
	t.Helper()
	claims := &authToken{
		User: userInfo{ID: user.ID, Username: user.Username, Perm: user.Perm},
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

type checkoutFixture struct {
	t      *testing.T
	st     *storage.Storage
	server *settings.Server
	clock  *time.Time
	alice  string
	bob    string
}

func newCheckoutFixture(t *testing.T) *checkoutFixture {
	t.Helper()

	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "docs"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "docs", "config.txt"), []byte("v1"), 0o600); err != nil {
		t.Fatal(err)
	}

	key := []byte("test-signing-key")
	now := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	st := twoUserCheckoutStorage(t, root, key, &now)

	alice, err := st.Users.Get("", false, uint(1))
	if err != nil {
		t.Fatal(err)
	}
	bob, err := st.Users.Get("", false, uint(2))
	if err != nil {
		t.Fatal(err)
	}

	return &checkoutFixture{
		t:      t,
		st:     st,
		server: &settings.Server{Root: root, EnableFileCheckout: true},
		clock:  &now,
		alice:  tokenFor(t, alice, key),
		bob:    tokenFor(t, bob, key),
	}
}

func (f *checkoutFixture) do(method, path, token string, body string) *httptest.ResponseRecorder {
	f.t.Helper()

	req, err := http.NewRequest(method, path, strings.NewReader(body))
	if err != nil {
		f.t.Fatalf("new request: %v", err)
	}
	req.Header.Set("X-Auth", token)

	rec := httptest.NewRecorder()
	handle(f.handler(method), "", f.st, f.server).ServeHTTP(rec, req)
	return rec
}

func (f *checkoutFixture) handler(method string) handleFunc {
	cache := diskcache.NewNoOp()
	switch method {
	case http.MethodGet:
		return resourceGetHandler
	case http.MethodPost:
		return resourcePostHandler(cache)
	case http.MethodPut:
		return resourcePutHandler
	case http.MethodDelete:
		return resourceDeleteHandler(cache)
	case http.MethodPatch:
		return resourcePatchHandler(cache)
	default:
		f.t.Fatalf("unsupported method %s", method)
		return nil
	}
}

// checkout issues a checkout through its own handler, returning the raw
// recorder so the caller can inspect status and body.
func (f *checkoutFixture) checkout(token, path, version string, duration int64) *httptest.ResponseRecorder {
	f.t.Helper()
	body, err := json.Marshal(checkoutRequest{Version: version, Duration: duration})
	if err != nil {
		f.t.Fatal(err)
	}

	req, err := http.NewRequest(http.MethodPost, "/api/checkout"+path, strings.NewReader(string(body)))
	if err != nil {
		f.t.Fatal(err)
	}
	req.Header.Set("X-Auth", token)

	rec := httptest.NewRecorder()
	handle(resourceCheckoutHandler, "/api/checkout", f.st, f.server).ServeHTTP(rec, req)
	return rec
}

func (f *checkoutFixture) renew(token, path, version string, duration int64) *httptest.ResponseRecorder {
	f.t.Helper()
	body, err := json.Marshal(checkoutRequest{Version: version, Duration: duration})
	if err != nil {
		f.t.Fatal(err)
	}
	req, err := http.NewRequest(http.MethodPut, "/api/checkout"+path, strings.NewReader(string(body)))
	if err != nil {
		f.t.Fatal(err)
	}
	req.Header.Set("X-Auth", token)

	rec := httptest.NewRecorder()
	handle(resourceCheckoutRenewHandler, "/api/checkout", f.st, f.server).ServeHTTP(rec, req)
	return rec
}

func (f *checkoutFixture) release(token, path, version string) *httptest.ResponseRecorder {
	f.t.Helper()
	body, err := json.Marshal(checkoutRequest{Version: version})
	if err != nil {
		f.t.Fatal(err)
	}
	req, err := http.NewRequest(http.MethodDelete, "/api/checkout"+path, strings.NewReader(string(body)))
	if err != nil {
		f.t.Fatal(err)
	}
	req.Header.Set("X-Auth", token)

	rec := httptest.NewRecorder()
	handle(resourceCheckoutReleaseHandler, "/api/checkout", f.st, f.server).ServeHTTP(rec, req)
	return rec
}

func (f *checkoutFixture) leaseKeyOf(path string) string {
	return filepath.Clean(filepath.Join(f.server.Root, path))
}

func (f *checkoutFixture) version(path string) string {
	f.t.Helper()
	info, err := os.Stat(filepath.Join(f.server.Root, path))
	if err != nil {
		f.t.Fatalf("stat %s: %v", path, err)
	}
	return fileVersionFromInfo(info.ModTime(), info.Size())
}

func TestCheckoutDeniesOtherUsersWrites(t *testing.T) {
	f := newCheckoutFixture(t)

	version := f.version("/docs/config.txt")

	// Alice checks the file out.
	rec := f.checkout(f.alice, "/docs/config.txt", version, 60)
	if rec.Code != http.StatusOK {
		t.Fatalf("alice checkout: status %d body %q", rec.Code, rec.Body.String())
	}
	var l lease.Lease
	if err := json.Unmarshal(rec.Body.Bytes(), &l); err != nil {
		t.Fatalf("decode lease: %v", err)
	}
	if l.HolderID != 1 || l.Version != version {
		t.Fatalf("unexpected lease %#v", l)
	}

	// Bob may still read it — reads are never blocked.
	if rec := f.do(http.MethodGet, "/docs/config.txt", f.bob, ""); rec.Code != http.StatusOK {
		t.Fatalf("bob read: status %d body %q", rec.Code, rec.Body.String())
	}

	// Bob's save is refused.
	rec = f.do(http.MethodPut, "/docs/config.txt", f.bob, "bob-wrote-this")
	if rec.Code != http.StatusLocked {
		t.Fatalf("bob save: expected 423, got %d body %q", rec.Code, rec.Body.String())
	}
	if data, _ := os.ReadFile(filepath.Join(f.server.Root, "docs", "config.txt")); string(data) != "v1" {
		t.Fatalf("bob's refused save still changed the file: %q", string(data))
	}

	// Bob's overwriting upload is refused as well.
	rec = f.do(http.MethodPost, "/docs/config.txt?override=true", f.bob, "bob-uploaded")
	if rec.Code != http.StatusLocked {
		t.Fatalf("bob upload: expected 423, got %d body %q", rec.Code, rec.Body.String())
	}

	// Bob's rename is refused.
	req, _ := http.NewRequest(http.MethodPatch, "/docs/config.txt?action=rename&destination=/docs/moved.txt", http.NoBody)
	req.Header.Set("X-Auth", f.bob)
	rec = httptest.NewRecorder()
	handle(resourcePatchHandler(diskcache.NewNoOp()), "", f.st, f.server).ServeHTTP(rec, req)
	if rec.Code != http.StatusLocked {
		t.Fatalf("bob rename: expected 423, got %d body %q", rec.Code, rec.Body.String())
	}

	// Bob's delete is refused, and the file is still there.
	if rec := f.do(http.MethodDelete, "/docs/config.txt", f.bob, ""); rec.Code != http.StatusLocked {
		t.Fatalf("bob delete: expected 423, got %d body %q", rec.Code, rec.Body.String())
	}
	if _, err := os.Stat(filepath.Join(f.server.Root, "docs", "config.txt")); err != nil {
		t.Fatalf("refused delete removed the file: %v", err)
	}
}

func TestCheckoutHolderMayRenameAndDelete(t *testing.T) {
	f := newCheckoutFixture(t)

	version := f.version("/docs/config.txt")
	if rec := f.checkout(f.alice, "/docs/config.txt", version, 60); rec.Code != http.StatusOK {
		t.Fatalf("checkout: %d %q", rec.Code, rec.Body.String())
	}

	// The holder may rename the checked-out file; the lease follows it.
	req, _ := http.NewRequest(http.MethodPatch, "/docs/config.txt?action=rename&destination=/docs/renamed.txt", http.NoBody)
	req.Header.Set("X-Auth", f.alice)
	rec := httptest.NewRecorder()
	handle(resourcePatchHandler(diskcache.NewNoOp()), "", f.st, f.server).ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("holder rename: expected 200, got %d %q", rec.Code, rec.Body.String())
	}

	// The claim moved to the new path: Bob is blocked there, not at the old one.
	if got, err := f.st.Leases.Get(f.leaseKeyOf("/docs/renamed.txt")); err != nil || got.HolderID != 1 {
		t.Fatalf("lease did not follow the rename: lease=%v err=%v", got, err)
	}
	if rec := f.do(http.MethodPut, "/docs/renamed.txt", f.bob, "bob"); rec.Code != http.StatusLocked {
		t.Fatalf("bob save at new path: expected 423, got %d", rec.Code)
	}

	// The holder may delete it; afterwards the lease must be gone.
	if rec := f.do(http.MethodDelete, "/docs/renamed.txt", f.alice, ""); rec.Code != http.StatusNoContent {
		t.Fatalf("holder delete: expected 204, got %d %q", rec.Code, rec.Body.String())
	}
	if _, err := f.st.Leases.Get(f.leaseKeyOf("/docs/renamed.txt")); err == nil {
		t.Fatal("lease survived the delete of its file")
	}
}

func TestCheckoutHolderMayWriteAndVersionFollows(t *testing.T) {
	f := newCheckoutFixture(t)

	version := f.version("/docs/config.txt")
	if rec := f.checkout(f.alice, "/docs/config.txt", version, 60); rec.Code != http.StatusOK {
		t.Fatalf("checkout: %d %q", rec.Code, rec.Body.String())
	}

	// The holder's own save goes through.
	rec := f.do(http.MethodPut, "/docs/config.txt", f.alice, "v2")
	if rec.Code != http.StatusOK {
		t.Fatalf("alice save: %d %q", rec.Code, rec.Body.String())
	}

	// The lease followed the write: renewing with the new version, the one the
	// client got back in ETag, succeeds; the old one is refused.
	newVersion := rec.Header().Get("ETag")
	if newVersion == "" {
		t.Fatal("save did not return the new ETag")
	}
	if rec := f.renew(f.alice, "/docs/config.txt", version, 60); rec.Code != http.StatusPreconditionFailed {
		t.Fatalf("renew with stale version: expected 412, got %d %q", rec.Code, rec.Body.String())
	}
	if rec := f.renew(f.alice, "/docs/config.txt", newVersion, 60); rec.Code != http.StatusOK {
		t.Fatalf("renew with current version: %d %q", rec.Code, rec.Body.String())
	}

	// Bob is still locked out after the holder's own write.
	if rec := f.do(http.MethodPut, "/docs/config.txt", f.bob, "bob"); rec.Code != http.StatusLocked {
		t.Fatalf("bob save after holder write: expected 423, got %d", rec.Code)
	}
}

func TestCheckoutRenewAndReleaseCheckHolderAndVersion(t *testing.T) {
	f := newCheckoutFixture(t)

	version := f.version("/docs/config.txt")
	if rec := f.checkout(f.alice, "/docs/config.txt", version, 60); rec.Code != http.StatusOK {
		t.Fatalf("checkout: %d %q", rec.Code, rec.Body.String())
	}

	// Bob cannot renew or release Alice's lease.
	if rec := f.renew(f.bob, "/docs/config.txt", version, 60); rec.Code != http.StatusForbidden {
		t.Fatalf("bob renew: expected 403, got %d %q", rec.Code, rec.Body.String())
	}
	if rec := f.release(f.bob, "/docs/config.txt", version); rec.Code != http.StatusForbidden {
		t.Fatalf("bob release: expected 403, got %d %q", rec.Code, rec.Body.String())
	}

	// Alice cannot release a version she no longer holds.
	if rec := f.release(f.alice, "/docs/config.txt", `"999"`); rec.Code != http.StatusPreconditionFailed {
		t.Fatalf("alice release stale version: expected 412, got %d %q", rec.Code, rec.Body.String())
	}

	// Alice's own release succeeds, after which Bob may write.
	if rec := f.release(f.alice, "/docs/config.txt", version); rec.Code != http.StatusNoContent {
		t.Fatalf("alice release: %d %q", rec.Code, rec.Body.String())
	}
	if rec := f.do(http.MethodPut, "/docs/config.txt", f.bob, "bob-after-release"); rec.Code != http.StatusOK {
		t.Fatalf("bob save after release: %d %q", rec.Code, rec.Body.String())
	}
}

func TestCheckoutLeaseExpiresOnFrozenClock(t *testing.T) {
	f := newCheckoutFixture(t)

	version := f.version("/docs/config.txt")
	if rec := f.checkout(f.alice, "/docs/config.txt", version, 60); rec.Code != http.StatusOK {
		t.Fatalf("checkout: %d %q", rec.Code, rec.Body.String())
	}

	// While live, Bob is blocked.
	if rec := f.do(http.MethodPut, "/docs/config.txt", f.bob, "bob"); rec.Code != http.StatusLocked {
		t.Fatalf("bob save while live: expected 423, got %d", rec.Code)
	}

	// Move the clock past the lease's end; the next check must let Bob in without
	// anyone having released the lease.
	*f.clock = f.clock.Add(61 * time.Second)
	if rec := f.do(http.MethodPut, "/docs/config.txt", f.bob, "bob-expired"); rec.Code != http.StatusOK {
		t.Fatalf("bob save after expiry: %d %q", rec.Code, rec.Body.String())
	}
}

func TestCheckoutRenameRaceYieldsOneHolder(t *testing.T) {
	f := newCheckoutFixture(t)

	// Bob renames the file while Alice races to check it out. The rename and
	// the acquire must resolve to exactly one outcome: either the rename wins
	// (and neither Alice's checkout of the old path nor a lease on it survives),
	// or the checkout wins (and Bob's rename is refused). They must never both
	// succeed, because that would leave a lease pointing at a path that no
	// longer exists, or two holders of the same file.
	const attempts = 200

	configPath := filepath.Join(f.server.Root, "docs", "config.txt")
	renamedPath := filepath.Join(f.server.Root, "docs", "renamed.txt")

	sawRenameWin, sawCheckoutWin := false, false
	for i := 0; i < attempts && !(sawRenameWin && sawCheckoutWin); i++ {
		// Reset the fixtures for each attempt: one file, no leases.
		if err := os.Rename(renamedPath, configPath); err != nil && !os.IsNotExist(err) {
			t.Fatalf("reset rename: %v", err)
		}
		if err := os.WriteFile(configPath, []byte("v1"), 0o600); err != nil {
			t.Fatalf("reset file: %v", err)
		}
		if err := f.st.Leases.Forget(filepath.Join(f.server.Root, "docs")); err != nil {
			t.Fatalf("reset leases: %v", err)
		}
		version := f.version("/docs/config.txt")

		start := make(chan struct{})
		renameDone := make(chan int, 1)
		checkoutDone := make(chan int, 1)

		go func() {
			<-start
			req, _ := http.NewRequest(http.MethodPatch, "/docs/config.txt?action=rename&destination=/docs/renamed.txt", http.NoBody)
			req.Header.Set("X-Auth", f.bob)
			rec := httptest.NewRecorder()
			handle(resourcePatchHandler(diskcache.NewNoOp()), "", f.st, f.server).ServeHTTP(rec, req)
			renameDone <- rec.Code
		}()
		go func() {
			<-start
			body, _ := json.Marshal(checkoutRequest{Version: version, Duration: 60})
			req, _ := http.NewRequest(http.MethodPost, "/api/checkout/docs/config.txt", strings.NewReader(string(body)))
			req.Header.Set("X-Auth", f.alice)
			rec := httptest.NewRecorder()
			handle(resourceCheckoutHandler, "/api/checkout", f.st, f.server).ServeHTTP(rec, req)
			checkoutDone <- rec.Code
		}()
		close(start)

		renameCode := <-renameDone
		checkoutCode := <-checkoutDone

		_, renamedErr := os.Stat(renamedPath)
		renameHappened := renamedErr == nil
		checkoutOK := checkoutCode == http.StatusOK

		if checkoutOK && renameHappened {
			t.Fatalf("attempt %d: both the checkout and the rename succeeded; lease and file diverged", i)
		}

		switch {
		case renameHappened:
			if renameCode != http.StatusOK {
				t.Fatalf("attempt %d: rename landed but reported %d", i, renameCode)
			}
			if checkoutCode != http.StatusNotFound && checkoutCode != http.StatusPreconditionFailed {
				t.Fatalf("attempt %d: rename won, so the checkout of the old path must lose, got %d", i, checkoutCode)
			}
			sawRenameWin = true
		case checkoutOK:
			if renameCode != http.StatusLocked {
				t.Fatalf("attempt %d: checkout won, so the rename must be refused, got %d", i, renameCode)
			}
			sawCheckoutWin = true
		default:
			t.Fatalf("attempt %d: neither won (rename=%d checkout=%d)", i, renameCode, checkoutCode)
		}

		// Whatever the winner, the lease must never name a path that does not
		// exist, and it must be exactly Alice's if she won. Acquire and rename
		// are both handlers that log through their own request, but stats here
		// run after both goroutines have reported, so reading the store is safe.
		heldByAlice, err := f.st.Leases.Conflicts(filepath.Join(f.server.Root, "docs", "config.txt"), 2, true)
		if err != nil {
			t.Fatalf("attempt %d: conflicts: %v", i, err)
		}
		if checkoutOK {
			if !heldByAlice {
				t.Fatalf("attempt %d: checkout succeeded but no lease protects the file", i)
			}
		} else if heldByAlice {
			t.Fatalf("attempt %d: lease survived a refused checkout", i)
		}
	}

	if !sawRenameWin || !sawCheckoutWin {
		t.Skipf("did not observe both race outcomes in %d attempts (rename=%t checkout=%t)", attempts, sawRenameWin, sawCheckoutWin)
	}
}

func TestCheckoutDisabledKeepsExistingBehavior(t *testing.T) {
	f := newCheckoutFixture(t)
	f.server.EnableFileCheckout = false

	// The checkout endpoints are not part of the API at all.
	if rec := f.checkout(f.alice, "/docs/config.txt", f.version("/docs/config.txt"), 60); rec.Code != http.StatusNotFound {
		t.Fatalf("checkout when disabled: expected 404, got %d", rec.Code)
	}

	// Concurrent writes to an unleased file behave exactly as before: both
	// users can write, last write wins.
	if rec := f.do(http.MethodPut, "/docs/config.txt", f.bob, "bob"); rec.Code != http.StatusOK {
		t.Fatalf("bob save with checkout disabled: %d %q", rec.Code, rec.Body.String())
	}
	if rec := f.do(http.MethodDelete, "/docs/config.txt", f.bob, ""); rec.Code != http.StatusNoContent {
		t.Fatalf("bob delete with checkout disabled: %d %q", rec.Code, rec.Body.String())
	}
}

func TestCheckoutRequiresMatchingVersion(t *testing.T) {
	f := newCheckoutFixture(t)

	if rec := f.checkout(f.alice, "/docs/config.txt", `"stale"`, 60); rec.Code != http.StatusPreconditionFailed {
		t.Fatalf("stale checkout: expected 412, got %d %q", rec.Code, rec.Body.String())
	}
	// Nothing was acquired.
	if rec := f.do(http.MethodPut, "/docs/config.txt", f.bob, "bob"); rec.Code != http.StatusOK {
		t.Fatalf("bob save after refused checkout: %d %q", rec.Code, rec.Body.String())
	}
}
