package fbhttp

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/asdine/storm/v3"

	fberrors "github.com/filebrowser/filebrowser/v2/errors"
	"github.com/filebrowser/filebrowser/v2/files"
	"github.com/filebrowser/filebrowser/v2/settings"
	"github.com/filebrowser/filebrowser/v2/share"
	"github.com/filebrowser/filebrowser/v2/storage"
	"github.com/filebrowser/filebrowser/v2/storage/bolt"
	"github.com/filebrowser/filebrowser/v2/users"
	"github.com/spf13/afero"
)

// pinTestEnv bundles the on-disk scope, storage and handler used by the pinned
// share tests. The scope is a real directory so rename-based replacement and
// in-place truncation behave exactly as they do on a production filesystem.
type pinTestEnv struct {
	t       *testing.T
	root    string
	scope   string
	store   *storage.Storage
	handler http.Handler
}

func newPinTestEnv(t *testing.T) *pinTestEnv {
	t.Helper()

	root := t.TempDir()
	scope := filepath.Join(root, "owner")
	if err := os.MkdirAll(scope, 0o755); err != nil {
		t.Fatalf("mkdir scope: %v", err)
	}

	db, err := storm.Open(filepath.Join(t.TempDir(), "db"))
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })

	st, err := bolt.NewStorage(db)
	if err != nil {
		t.Fatalf("storage: %v", err)
	}
	if err := st.Users.Save(&users.User{
		Username: "owner",
		Password: "pw",
		Perm: users.Permissions{
			Share:    true,
			Download: true,
		},
	}); err != nil {
		t.Fatalf("save user: %v", err)
	}
	if err := st.Settings.Save(&settings.Settings{Key: []byte("test-signing-key")}); err != nil {
		t.Fatalf("save settings: %v", err)
	}
	st.Users = &customFSUser{
		Store: st.Users,
		fs:    afero.NewBasePathFs(afero.NewOsFs(), scope),
	}

	return &pinTestEnv{
		t:       t,
		root:    root,
		scope:   scope,
		store:   st,
		handler: handle(publicDlHandler, "", st, &settings.Server{}),
	}
}

func (e *pinTestEnv) writeFile(name, content string) {
	e.t.Helper()
	path := filepath.Join(e.scope, filepath.FromSlash(name))
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		e.t.Fatalf("mkdir for %s: %v", name, err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		e.t.Fatalf("write %s: %v", name, err)
	}
}

func (e *pinTestEnv) readFile(name string) []byte {
	e.t.Helper()
	b, err := os.ReadFile(filepath.Join(e.scope, filepath.FromSlash(name)))
	if err != nil {
		e.t.Fatalf("read %s: %v", name, err)
	}
	return b
}

func (e *pinTestEnv) savePinnedLink(hash, vpath string, content []byte) *share.Link {
	e.t.Helper()
	sum := sha256.Sum256(content)
	link := &share.Link{
		Hash:       hash,
		Path:       vpath,
		UserID:     1,
		Pinned:     true,
		PinnedSize: int64(len(content)),
		PinnedHash: hex.EncodeToString(sum[:]),
	}
	if err := e.store.Share.Save(link); err != nil {
		e.t.Fatalf("save share: %v", err)
	}
	return link
}

func (e *pinTestEnv) download(hash string, modifiers ...func(*http.Request)) *httptest.ResponseRecorder {
	e.t.Helper()
	req := newHTTPRequest(e.t, append([]func(*http.Request){
		func(r *http.Request) { r.URL.Path = hash },
	}, modifiers...)...)
	rec := httptest.NewRecorder()
	e.handler.ServeHTTP(rec, req)
	return rec
}

// userFs returns the owner's scoped filesystem, mirroring what the production
// handler attaches to the request user, for focused FileInfo tests.
func (e *pinTestEnv) userFs() afero.Fs {
	return files.NewScopedFs(afero.NewBasePathFs(afero.NewOsFs(), e.scope), "/")
}

func sha256Hex(t *testing.T, b []byte) string {
	t.Helper()
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// TestPinnedShareServesOriginalBytes is the happy path: a pinned share keeps
// returning the exact bytes captured at creation, and the response digest
// matches the pinned identity.
func TestPinnedShareServesOriginalBytes(t *testing.T) {
	t.Parallel()

	env := newPinTestEnv(t)
	original := []byte("version one — the audited contents\n")
	env.writeFile("/report.txt", string(original))
	env.savePinnedLink("h1", "/report.txt", original)

	rec := env.download("h1")
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d body=%q", rec.Code, rec.Body.String())
	}
	if !bytes.Equal(rec.Body.Bytes(), original) {
		t.Fatalf("response bytes differ from pinned version")
	}
	if got := sha256Hex(t, rec.Body.Bytes()); got != sha256Hex(t, original) {
		t.Fatalf("response hash %s != pinned hash %s", got, sha256Hex(t, original))
	}
	if rec.Header().Get("Content-Length") != fmt.Sprintf("%d", len(original)) {
		t.Fatalf("unexpected Content-Length: %q", rec.Header().Get("Content-Length"))
	}
}

// TestPinnedShareRejectsSameNameReplacement is the core guarantee: after the
// owner swaps the same path for a different file, the old link must not expose
// the new bytes — neither through the download nor the metadata endpoint — and
// must report an explicit 410 Gone invalidation.
func TestPinnedShareRejectsSameNameReplacement(t *testing.T) {
	t.Parallel()

	env := newPinTestEnv(t)
	original := []byte("original contents")
	replacement := []byte("totally different replacement contents")
	env.writeFile("/doc.txt", string(original))
	env.savePinnedLink("h2", "/doc.txt", original)

	// Baseline: original bytes are served.
	if rec := env.download("h2"); rec.Code != http.StatusOK || !bytes.Equal(rec.Body.Bytes(), original) {
		t.Fatalf("baseline download failed: code=%d", rec.Code)
	}

	// Replace the file at the same path with another version.
	env.writeFile("/doc.txt", string(replacement))

	rec := env.download("h2")
	if rec.Code != http.StatusGone {
		t.Fatalf("expected 410 Gone after replacement, got %d body=%q", rec.Code, rec.Body.String())
	}
	if bytes.Contains(rec.Body.Bytes(), replacement) {
		t.Fatalf("VULNERABLE: replacement bytes leaked through the stale link: %q", rec.Body.String())
	}

	// The metadata endpoint must invalidate in exactly the same way rather than
	// describing the new file.
	metaReq := newHTTPRequest(t, func(r *http.Request) { r.URL.Path = "h2" })
	metaRec := httptest.NewRecorder()
	handle(publicShareHandler, "", env.store, &settings.Server{}).ServeHTTP(metaRec, metaReq)
	if metaRec.Code != http.StatusGone {
		t.Fatalf("metadata endpoint expected 410, got %d", metaRec.Code)
	}
	if bytes.Contains(metaRec.Body.Bytes(), replacement) {
		t.Fatalf("VULNERABLE: replacement metadata leaked: %q", metaRec.Body.String())
	}
}

// TestPinnedShareInvalidatesOnMoveAndDelete covers the other two loss modes:
// moving the source away (a new file takes the name) and deleting it outright.
func TestPinnedShareInvalidatesOnMoveAndDelete(t *testing.T) {
	t.Parallel()

	t.Run("moved away, new file takes the name", func(t *testing.T) {
		t.Parallel()
		env := newPinTestEnv(t)
		original := []byte("movable original")
		env.writeFile("/movable.txt", string(original))
		env.savePinnedLink("hm", "/movable.txt", original)

		if err := os.Rename(
			filepath.Join(env.scope, "movable.txt"),
			filepath.Join(env.scope, "movable-archive.txt"),
		); err != nil {
			t.Fatalf("rename: %v", err)
		}
		env.writeFile("/movable.txt", "a brand new file at the old name")

		rec := env.download("hm")
		if rec.Code != http.StatusGone {
			t.Fatalf("expected 410 after move, got %d body=%q", rec.Code, rec.Body.String())
		}
	})

	t.Run("deleted", func(t *testing.T) {
		t.Parallel()
		env := newPinTestEnv(t)
		original := []byte("doomed contents")
		env.writeFile("/doomed.txt", string(original))
		env.savePinnedLink("hd", "/doomed.txt", original)

		if err := os.Remove(filepath.Join(env.scope, "doomed.txt")); err != nil {
			t.Fatalf("remove: %v", err)
		}

		rec := env.download("hd")
		if rec.Code != http.StatusGone {
			t.Fatalf("expected 410 after deletion, got %d body=%q", rec.Code, rec.Body.String())
		}
	})
}

// TestPinnedShareSameLengthDifferentBytes ensures length alone is never treated
// as identity: a same-length replacement must still be rejected by the digest.
func TestPinnedShareSameLengthDifferentBytes(t *testing.T) {
	t.Parallel()

	env := newPinTestEnv(t)
	original := []byte("0123456789abcdef")    // 16 bytes
	replacement := []byte("fedcba9876543210") // 16 bytes, different content
	env.writeFile("/fixed.bin", string(original))
	env.savePinnedLink("hl", "/fixed.bin", original)

	env.writeFile("/fixed.bin", string(replacement))

	rec := env.download("hl")
	if rec.Code != http.StatusGone {
		t.Fatalf("expected 410 for same-length replacement, got %d", rec.Code)
	}
	if bytes.Equal(rec.Body.Bytes(), replacement) {
		t.Fatal("VULNERABLE: same-length replacement served")
	}
}

// TestPinnedShareRangeAndResume verifies interrupted/resumed downloads: every
// accepted range response hashes to the corresponding slice of the pinned
// bytes, and the assembled full body equals the original exactly.
func TestPinnedShareRangeAndResume(t *testing.T) {
	t.Parallel()

	env := newPinTestEnv(t)
	original := bytes.Repeat([]byte("abcdefghij"), 200) // 2000 bytes
	env.writeFile("/big.bin", string(original))
	env.savePinnedLink("hr", "/big.bin", original)

	ranges := []struct {
		header string
		start  int64
		end    int64 // inclusive
	}{
		{"bytes=0-99", 0, 99},
		{"bytes=500-599", 500, 599},
		{"bytes=1900-", 1900, 1999}, // open-ended suffix, like a resume
	}

	var assembled bytes.Buffer
	for _, rg := range ranges {
		rec := env.download("hr", func(r *http.Request) { r.Header.Set("Range", rg.header) })
		if rec.Code != http.StatusPartialContent {
			t.Fatalf("range %q: expected 206, got %d body=%q", rg.header, rec.Code, rec.Body.String())
		}
		want := original[rg.start : rg.end+1]
		if !bytes.Equal(rec.Body.Bytes(), want) {
			t.Fatalf("range %q returned %d bytes, want %d, hash mismatch",
				rg.header, rec.Body.Len(), len(want))
		}
		if got := sha256Hex(t, rec.Body.Bytes()); got != sha256Hex(t, want) {
			t.Fatalf("range %q hash mismatch", rg.header)
		}
		assembled.Write(rec.Body.Bytes())
	}

	// Reassembling the first and last chunk plus the middle one must not produce
	// a spliced body: the independently served ranges must be byte-identical to
	// slices of one immutable version.
	if assembled.Len() != 300 {
		t.Fatalf("assembled length = %d, want 300", assembled.Len())
	}
	if got := sha256Hex(t, original[0:100]); got != sha256Hex(t, env.download("hr", func(r *http.Request) {
		r.Header.Set("Range", "bytes=0-99")
	}).Body.Bytes()) {
		t.Fatal("repeated range request did not return stable bytes")
	}
}

// TestPinnedShareConcurrentReplacement races a streaming in-place replacement
// against many concurrent downloads. Because every response is served from an
// immutable snapshot, any successful 200 must hash exactly to the pinned
// version; a request whose pre-flight verification catches the replacement
// gets an explicit 410. There is no third outcome — no spliced body, no
// replacement bytes, no truncated transfer.
func TestPinnedShareConcurrentReplacement(t *testing.T) {
	t.Parallel()

	env := newPinTestEnv(t)
	original := bytes.Repeat([]byte("A"), 4096)
	replacement := bytes.Repeat([]byte("B"), 4096)
	env.writeFile("/race.bin", string(original))
	env.savePinnedLink("hc", "/race.bin", original)

	origHash := sha256Hex(t, original)
	replHash := sha256Hex(t, replacement)

	var wg sync.WaitGroup
	var mu sync.Mutex
	var cleanOriginals, invalidations, foreignBodies, spliced int
	const downloaders = 64

	// One writer repeatedly truncates and rewrites the file in place, the same
	// primitive writeFile (O_TRUNC + write) uses on upload override.
	wg.Add(1)
	go func() {
		defer wg.Done()
		path := filepath.Join(env.scope, "race.bin")
		for i := 0; i < 50; i++ {
			_ = os.WriteFile(path, replacement, 0o600)
			_ = os.WriteFile(path, original, 0o600)
		}
	}()

	for i := 0; i < downloaders; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			rec := env.download("hc")

			mu.Lock()
			defer mu.Unlock()

			switch rec.Code {
			case http.StatusOK:
				body := rec.Body.Bytes()
				switch sha256Hex(t, body) {
				case origHash:
					cleanOriginals++
				case replHash:
					foreignBodies++
				default:
					spliced++
				}
			case http.StatusGone:
				invalidations++
			default:
				t.Errorf("unexpected status %d during concurrent replacement", rec.Code)
			}
		}()
	}
	wg.Wait()

	if foreignBodies > 0 {
		t.Fatalf("VULNERABLE: %d downloads served replacement-version bytes", foreignBodies)
	}
	if spliced > 0 {
		t.Fatalf("VULNERABLE: %d downloads returned spliced/unknown bytes", spliced)
	}
	if cleanOriginals == 0 {
		t.Fatal("expected at least one clean pinned download")
	}
	t.Logf("concurrent result: clean original=%d invalidated=%d", cleanOriginals, invalidations)
}

// TestPinnedShareKeepsPasswordExpiryAndOwnerChecks makes sure pinning does not
// weaken the existing gates: password auth, expiry cleanup and owner
// permission revocation are all still enforced before any byte is served.
func TestPinnedShareKeepsPasswordExpiryAndOwnerChecks(t *testing.T) {
	t.Parallel()

	env := newPinTestEnv(t)
	original := []byte("secret pinned bytes")
	env.writeFile("/secret.txt", string(original))

	t.Run("password still required", func(t *testing.T) {
		t.Parallel()
		local := newPinTestEnv(t)
		local.writeFile("/secret.txt", string(original))
		sum := sha256.Sum256(original)
		link := &share.Link{
			Hash:         "hp",
			Path:         "/secret.txt",
			UserID:       1,
			Pinned:       true,
			PinnedSize:   int64(len(original)),
			PinnedHash:   hex.EncodeToString(sum[:]),
			PasswordHash: "$2y$10$TFAmdCbyd/mEZDe5fUeZJu.MaJQXRTwdqb/IQV.eTn6dWrF58gCSe",
			Token:        "bypass-token",
		}
		if err := local.store.Share.Save(link); err != nil {
			t.Fatalf("save: %v", err)
		}

		if rec := local.download("hp"); rec.Code != http.StatusUnauthorized {
			t.Fatalf("no credentials: expected 401, got %d", rec.Code)
		}
		rec := local.download("hp", func(r *http.Request) { r.URL.RawQuery = "token=bypass-token" })
		if rec.Code != http.StatusOK || !bytes.Equal(rec.Body.Bytes(), original) {
			t.Fatalf("valid token: expected 200 + pinned bytes, got %d", rec.Code)
		}
	})

	t.Run("owner download permission revoked", func(t *testing.T) {
		t.Parallel()
		local := newPinTestEnv(t)
		local.writeFile("/secret.txt", string(original))
		local.savePinnedLink("hd", "/secret.txt", original)

		owner, err := local.store.Users.Get(local.root, false, uint(1))
		if err != nil {
			t.Fatalf("get owner: %v", err)
		}
		owner.Perm.Download = false
		if err := local.store.Users.Save(owner); err != nil {
			t.Fatalf("save owner: %v", err)
		}

		if rec := local.download("hd"); rec.Code != http.StatusForbidden {
			t.Fatalf("expected 403 after permission revocation, got %d", rec.Code)
		}
	})

	t.Run("expired link is gone", func(t *testing.T) {
		t.Parallel()
		local := newPinTestEnv(t)
		local.writeFile("/secret.txt", string(original))
		link := local.savePinnedLink("he", "/secret.txt", original)
		link.Expire = 1 // 1970-01-01: already expired
		if err := local.store.Share.Save(link); err != nil {
			t.Fatalf("save expiry: %v", err)
		}

		if rec := local.download("he"); rec.Code != http.StatusNotFound {
			t.Fatalf("expired share expected 404, got %d", rec.Code)
		}
	})
}

// TestPinnedShareCreationRecordsIdentity drives the real POST handler to prove
// the persisted link carries the content identity, and that requesting a pin on
// a directory is rejected.
func TestPinnedShareCreationRecordsIdentity(t *testing.T) {
	t.Parallel()

	key := []byte("test-signing-key")
	perm := users.Permissions{Share: true, Download: true}

	t.Run("file pin stores size and digest", func(t *testing.T) {
		t.Parallel()
		root := t.TempDir()
		scope := filepath.Join(root, "owner")
		if err := os.MkdirAll(scope, 0o755); err != nil {
			t.Fatal(err)
		}
		content := []byte("pin me at creation")
		if err := os.WriteFile(filepath.Join(scope, "pin.txt"), content, 0o600); err != nil {
			t.Fatal(err)
		}
		st := scopedUserStorage(t, scope, perm, key)

		req, _ := http.NewRequest(http.MethodPost, "/pin.txt", strings.NewReader(`{"pinVersion":true}`))
		req.Header.Set("X-Auth", signToken(t, perm, key))
		rec := httptest.NewRecorder()
		handle(sharePostHandler, "", st, &settings.Server{Root: root}).ServeHTTP(rec, req)

		if rec.Code != http.StatusOK {
			t.Fatalf("expected 200, got %d body=%q", rec.Code, rec.Body.String())
		}
		var resp shareResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
			t.Fatalf("decode: %v", err)
		}
		if !resp.Pinned {
			t.Fatal("response should report pinned=true")
		}

		stored, err := st.Share.GetByHash(resp.Hash)
		if err != nil {
			t.Fatalf("reload share: %v", err)
		}
		if !stored.Pinned || stored.PinnedSize != int64(len(content)) {
			t.Fatalf("pin fields not persisted: %+v", stored)
		}
		if stored.PinnedHash != sha256Hex(t, content) {
			t.Fatalf("stored digest %q != content digest", stored.PinnedHash)
		}
	})

	t.Run("directory pin is rejected", func(t *testing.T) {
		t.Parallel()
		root := t.TempDir()
		scope := filepath.Join(root, "owner")
		if err := os.MkdirAll(filepath.Join(scope, "folder"), 0o755); err != nil {
			t.Fatal(err)
		}
		st := scopedUserStorage(t, scope, perm, key)

		req, _ := http.NewRequest(http.MethodPost, "/folder", strings.NewReader(`{"pinVersion":true}`))
		req.Header.Set("X-Auth", signToken(t, perm, key))
		rec := httptest.NewRecorder()
		handle(sharePostHandler, "", st, &settings.Server{Root: root}).ServeHTTP(rec, req)

		if rec.Code != http.StatusBadRequest {
			t.Fatalf("expected 400 for directory pin, got %d body=%q", rec.Code, rec.Body.String())
		}
	})

	t.Run("ordinary share stays unpinned", func(t *testing.T) {
		t.Parallel()
		root := t.TempDir()
		scope := filepath.Join(root, "owner")
		if err := os.MkdirAll(scope, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(scope, "plain.txt"), []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
		st := scopedUserStorage(t, scope, perm, key)

		req, _ := http.NewRequest(http.MethodPost, "/plain.txt", strings.NewReader(`{}`))
		req.Header.Set("X-Auth", signToken(t, perm, key))
		rec := httptest.NewRecorder()
		handle(sharePostHandler, "", st, &settings.Server{Root: root}).ServeHTTP(rec, req)

		if rec.Code != http.StatusOK {
			t.Fatalf("expected 200, got %d", rec.Code)
		}
		var resp shareResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
			t.Fatalf("decode: %v", err)
		}
		if resp.Pinned {
			t.Fatal("ordinary share must not be pinned")
		}
	})
}

// TestUnpinnedShareFollowsReplacement proves the legacy behaviour is untouched:
// a normal link keeps resolving whatever lives at the path, including a
// same-name replacement. Old links therefore work exactly as before.
func TestUnpinnedShareFollowsReplacement(t *testing.T) {
	t.Parallel()

	env := newPinTestEnv(t)
	original := []byte("old")
	replacement := []byte("new contents at the same path")
	env.writeFile("/legacy.txt", string(original))
	if err := env.store.Share.Save(&share.Link{Hash: "hu", Path: "/legacy.txt", UserID: 1}); err != nil {
		t.Fatalf("save: %v", err)
	}

	env.writeFile("/legacy.txt", string(replacement))

	rec := env.download("hu")
	if rec.Code != http.StatusOK {
		t.Fatalf("legacy share expected 200, got %d", rec.Code)
	}
	if !bytes.Equal(rec.Body.Bytes(), replacement) {
		t.Fatalf("legacy link should follow the replacement, got %q", rec.Body.String())
	}
}

// TestDirectoryShareUnchanged ensures directory shares still list and archive
// dynamically when pinning is not requested.
func TestDirectoryShareUnchanged(t *testing.T) {
	t.Parallel()

	env := newPinTestEnv(t)
	env.writeFile("/dir/a.txt", "alpha")
	env.writeFile("/dir/b.txt", "beta")
	if err := env.store.Share.Save(&share.Link{Hash: "hx", Path: "/dir", UserID: 1}); err != nil {
		t.Fatalf("save: %v", err)
	}

	// Listing endpoint.
	metaReq := newHTTPRequest(t, func(r *http.Request) { r.URL.Path = "hx/" })
	metaRec := httptest.NewRecorder()
	handle(publicShareHandler, "", env.store, &settings.Server{}).ServeHTTP(metaRec, metaReq)
	if metaRec.Code != http.StatusOK {
		t.Fatalf("directory listing expected 200, got %d body=%q", metaRec.Code, metaRec.Body.String())
	}

	// A newly added file becomes reachable through the directory share, i.e.
	// dynamic semantics are preserved.
	env.writeFile("/dir/c.txt", "gamma")
	dlReq := newHTTPRequest(t, func(r *http.Request) { r.URL.Path = "hx/c.txt" })
	dlRec := httptest.NewRecorder()
	env.handler.ServeHTTP(dlRec, dlReq)
	if dlRec.Code != http.StatusOK || dlRec.Body.String() != "gamma" {
		t.Fatalf("new file via directory share: expected 200/gamma, got %d/%q", dlRec.Code, dlRec.Body.String())
	}
}

// TestVerifyAndServePinnedSnapshot is a focused test for the snapshot
// semantics: verifyPinnedShare rejects any non-matching or missing source with
// an invalidation error, and once a snapshot is taken, servePinnedFile keeps
// returning those exact bytes even after the source file is replaced or
// deleted underneath it.
func TestVerifyAndServePinnedSnapshot(t *testing.T) {
	t.Parallel()

	original := []byte("immutable pinned bytes")
	pinnedHash := sha256Hex(t, original)

	t.Run("verify accepts the matching version", func(t *testing.T) {
		t.Parallel()
		env := newPinTestEnv(t)
		env.writeFile("/v.txt", string(original))
		info, err := files.NewFileInfo(&files.FileOptions{
			Fs:      env.userFs(),
			Path:    "/v.txt",
			Checker: allowChecker{},
		})
		if err != nil {
			t.Fatalf("stat: %v", err)
		}
		link := &share.Link{PinnedHash: pinnedHash, PinnedSize: int64(len(original))}
		snapshot, err := verifyPinnedShare(link, info)
		if err != nil {
			t.Fatalf("verify should accept matching content: %v", err)
		}
		if !bytes.Equal(snapshot, original) {
			t.Fatal("snapshot does not match pinned bytes")
		}
	})

	t.Run("verify rejects a same-name replacement", func(t *testing.T) {
		t.Parallel()
		env := newPinTestEnv(t)
		env.writeFile("/v.txt", "different bytes live at the path now")
		info, err := files.NewFileInfo(&files.FileOptions{
			Fs:      env.userFs(),
			Path:    "/v.txt",
			Checker: allowChecker{},
		})
		if err != nil {
			t.Fatalf("stat: %v", err)
		}
		link := &share.Link{PinnedHash: pinnedHash, PinnedSize: int64(len(original))}
		if _, err := verifyPinnedShare(link, info); !errors.Is(err, fberrors.ErrShareVersionInvalid) {
			t.Fatalf("expected ErrShareVersionInvalid, got %v", err)
		}
	})

	t.Run("served bytes survive source replacement and deletion", func(t *testing.T) {
		t.Parallel()
		env := newPinTestEnv(t)
		env.writeFile("/v.txt", string(original))
		env.savePinnedLink("hs", "/v.txt", original)

		// First response: capture the pinned bytes through the real handler.
		first := env.download("hs")
		if first.Code != http.StatusOK || !bytes.Equal(first.Body.Bytes(), original) {
			t.Fatalf("initial pinned download failed: code=%d", first.Code)
		}

		// Destroy every way the path could still resolve to the original.
		env.writeFile("/v.txt", "completely new contents")
		if err := os.Remove(filepath.Join(env.scope, "v.txt")); err != nil {
			t.Fatalf("remove source: %v", err)
		}

		// A fresh request must now report invalidation, not serve the new file.
		gone := env.download("hs")
		if gone.Code != http.StatusGone {
			t.Fatalf("expected 410 after deletion, got %d", gone.Code)
		}

		// And serving a previously captured snapshot is unaffected by the loss.
		req := httptest.NewRequest(http.MethodGet, "/h", nil)
		rec := httptest.NewRecorder()
		file := &files.FileInfo{Name: "v.txt"}
		if status, err := servePinnedFile(rec, req, file, original); status != 0 || err != nil {
			t.Fatalf("serve snapshot: status=%d err=%v", status, err)
		}
		if !bytes.Equal(rec.Body.Bytes(), original) {
			t.Fatal("snapshot response changed after the source was removed")
		}
	})
}

// allowChecker permits every path, standing in for the rule checker in focused
// unit tests that do not exercise rule enforcement.
type allowChecker struct{}

func (allowChecker) Check(string) bool { return true }
