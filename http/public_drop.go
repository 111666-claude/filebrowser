package fbhttp

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strings"

	"github.com/filebrowser/filebrowser/v2/files"
)

// dropInfoResponse is what an anonymous visitor's browser needs to render the
// upload form for a drop-off link. It deliberately carries nothing about the
// contents of the shared directory: no listing, no names, no counts.
type dropInfoResponse struct {
	Hash            string   `json:"hash"`
	Name            string   `json:"name"`
	HasPassword     bool     `json:"hasPassword"`
	Expire          int64    `json:"expire"`
	MaxFileSize     int64    `json:"maxFileSize"`
	AllowExtensions []string `json:"allowExtensions"`
}

// withDropShare resolves and authenticates a drop-off (upload-only) share hash
// and rebase the owner's filesystem onto the shared directory, mirroring
// withHashFile. It is the only entry point through which an anonymous visitor
// can touch a DropOnly link: regular public share routes reject those links in
// withHashFile, so no read or listing path ever reaches this middleware.
var withDropShare = func(fn handleFunc) handleFunc {
	return func(w http.ResponseWriter, r *http.Request, d *data) (int, error) {
		hash, _ := ifPathWithName(r)
		link, err := d.store.Share.GetByHash(hash)
		if err != nil {
			// GetByHash deletes and returns ErrNotExist for an expired link, so
			// expiry is enforced here without an extra check.
			return errToStatus(err), err
		}

		status, err := authenticateShareRequest(r, link)
		if status != 0 || err != nil {
			return status, err
		}

		if !link.DropOnly {
			// Do not let a read/share hash be driven through the upload route.
			return http.StatusForbidden, nil
		}

		user, err := d.store.Users.Get(d.server.Root, d.server.FollowExternalSymlinks, link.UserID)
		if err != nil {
			return errToStatus(err), err
		}

		if !user.Perm.Share {
			return http.StatusForbidden, nil
		}

		basePath := slashClean(link.Path)

		// The shared root must still be an existing directory. It could have
		// been removed after the link was created; Stat goes through the
		// owner's scoped fs and therefore also blocks an escaping symlink,
		// mirroring the check performed when the link was created.
		info, err := user.Fs.Stat(basePath)
		if err != nil {
			return errToStatus(err), err
		}
		if !info.IsDir() {
			return http.StatusGone, fmt.Errorf("shared directory no longer exists")
		}

		// Same confinement as a regular share: unless external symlinks are
		// explicitly allowed, this is a ScopedFs rooted at the shared
		// directory, so neither a crafted filename nor a symlink planted
		// inside the folder can lead a write outside it.
		user.Fs = files.NewFs(user.Fs, basePath, d.server.FollowExternalSymlinks)
		d.user = user
		d.checkerPrefix = basePath
		d.dropLink = link

		return fn(w, r, d)
	}
}

// publicDropInfoHandler answers the pre-flight request the upload page makes
// to learn the link's constraints. It never reads the directory.
var publicDropInfoHandler = withDropShare(func(w http.ResponseWriter, r *http.Request, d *data) (int, error) {
	link := d.dropLink
	name := filepath.Base(strings.TrimRight(slashClean(link.Path), "/"))

	return renderJSON(w, r, &dropInfoResponse{
		Hash:            link.Hash,
		Name:            name,
		HasPassword:     link.PasswordHash != "",
		Expire:          link.Expire,
		MaxFileSize:     link.MaxFileSize,
		AllowExtensions: link.AllowExtensions,
	})
})

// publicDropUploadHandler accepts one new file per POST. The request body is
// the raw file content; the destination filename travels in the X-File-Name
// header (multipart forms would themselves parse attacker-controlled paths).
//
// Guarantees:
//   - The destination can only be a plain file directly in the shared
//     directory. Sub-paths, traversal and encoded separators are rejected.
//   - Existing files are never overwritten: creation uses O_CREATE|O_EXCL,
//     which makes the concurrent same-name race resolve to a single winner
//     with every loser getting 409.
//   - A failed upload leaves nothing behind: the partially written destination
//     is removed on every error path.
var publicDropUploadHandler = withDropShare(func(w http.ResponseWriter, r *http.Request, d *data) (int, error) {
	link := d.dropLink

	// The browser sends the name percent-encoded: HTTP header values must be
	// ASCII, and this also keeps non-ASCII names intact. PathUnescape (rather
	// than QueryUnescape) is used on purpose so a literal "+" in a filename is
	// not rewritten to a space.
	rawName, err := url.PathUnescape(r.Header.Get("X-File-Name"))
	if err != nil {
		return http.StatusBadRequest, fmt.Errorf("invalid X-File-Name header: %w", err)
	}
	name, status, err := sanitizeDropName(rawName)
	if err != nil {
		return status, err
	}

	if !extensionAllowed(link.AllowExtensions, name) {
		return http.StatusBadRequest, fmt.Errorf("file extension is not allowed by this link")
	}

	dst := path.Join("/", name)

	// Honor the owner's and the global rules, exactly as an authenticated
	// upload through resourcePostHandler does. checkerPrefix makes the rule
	// match against the path in the owner's original scope, not the rebased
	// one.
	if !d.Check(dst) {
		return http.StatusForbidden, nil
	}

	// Reject an oversized upload before streaming it to disk. A chunked
	// request without Content-Length is bounded below by the limited copy, so
	// the declared length is an early reject rather than the only bound.
	if link.MaxFileSize > 0 && r.ContentLength > link.MaxFileSize {
		return http.StatusRequestEntityTooLarge, fmt.Errorf("file exceeds the %d-byte limit of this link", link.MaxFileSize)
	}

	// O_EXCL is the deterministic answer to same-name submissions, including
	// two requests racing: the kernel creates the file for exactly one caller;
	// the other gets EEXIST, which maps to 409. No upload ever truncates an
	// existing file, so overwrite and delete are impossible through this
	// route. The handle returned here is the only one ever used to write the
	// file, so nothing can swap the destination between create and write.
	openFile, err := d.user.Fs.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_EXCL, d.settings.FileMode)
	if err != nil {
		if errors.Is(err, os.ErrExist) {
			return http.StatusConflict, fmt.Errorf("a file named %q already exists", name)
		}
		return errToStatus(err), err
	}

	// Every failure from here on must remove the half-written file so the
	// shared directory only ever contains complete uploads.
	success := false
	defer func() {
		if !success {
			_ = d.user.Fs.Remove(dst)
		}
	}()

	var reader io.Reader = r.Body
	if link.MaxFileSize > 0 {
		// One byte past the limit lets an over-length chunked body be detected
		// instead of silently truncated.
		reader = io.LimitReader(r.Body, link.MaxFileSize+1)
	}

	written, err := io.Copy(openFile, reader)
	if err != nil {
		return http.StatusInternalServerError, fmt.Errorf("could not write uploaded file: %w", err)
	}

	// Sync before close so a returned upload is durable rather than sitting in
	// the page cache.
	if err := openFile.Sync(); err != nil {
		return http.StatusInternalServerError, fmt.Errorf("could not sync uploaded file: %w", err)
	}
	if err := openFile.Close(); err != nil {
		return http.StatusInternalServerError, err
	}

	if link.MaxFileSize > 0 && written > link.MaxFileSize {
		return http.StatusRequestEntityTooLarge, fmt.Errorf("file exceeds the %d-byte limit of this link", link.MaxFileSize)
	}

	// A request that advertised a Content-Length but delivered fewer bytes
	// (client abort, broken proxy) must not leave a truncated "successful"
	// upload behind: the deferred cleanup removes it.
	if r.ContentLength >= 0 && written != r.ContentLength {
		return http.StatusBadRequest, fmt.Errorf("upload interrupted: expected %d bytes, received %d", r.ContentLength, written)
	}

	success = true
	w.Header().Set("Location", path.Join("/api/public/drop", link.Hash, name))
	return renderJSON(w, r, map[string]any{"name": name, "size": written})
})

// sanitizeDropName validates the visitor-supplied filename. The result is a
// single path component with no directory part, so the rebased ScopedFs always
// resolves it directly inside the shared directory.
func sanitizeDropName(raw string) (string, int, error) {
	name := strings.TrimSpace(raw)
	if name == "" {
		return "", http.StatusBadRequest, fmt.Errorf("missing X-File-Name header")
	}

	// Reject NUL and every separator outright. Rejecting "/" and "\" before
	// any cleaning means URL-encoded slashes, Windows backslashes and absolute
	// paths can never introduce a directory component on any host — on POSIX
	// a backslash is technically a legal filename character, but accepting it
	// here would make the same link behave differently when the storage is
	// served from Windows — and "."/".." can never be assembled into a
	// traversal.
	if strings.ContainsRune(name, 0) || strings.ContainsAny(name, `/\`) {
		return "", http.StatusBadRequest, fmt.Errorf("file name must not contain path separators")
	}
	if name == "." || name == ".." {
		return "", http.StatusBadRequest, fmt.Errorf("invalid file name")
	}

	cleaned := path.Clean("/" + name)
	cleaned = strings.TrimPrefix(cleaned, "/")
	if cleaned == "" || cleaned == "." || cleaned == ".." || strings.ContainsAny(cleaned, `/\`) {
		return "", http.StatusBadRequest, fmt.Errorf("invalid file name")
	}

	// Most local filesystems cap a single name component at 255 bytes. Reject
	// longer names here so the failure is a 400 instead of an OS-level
	// ENAMETOOLONG surfacing as a 500.
	if len(cleaned) > 255 {
		return "", http.StatusBadRequest, fmt.Errorf("file name exceeds 255 bytes")
	}

	return cleaned, 0, nil
}

// extensionAllowed reports whether name's suffix is on the link's allowlist.
// An empty allowlist means every suffix is accepted. The comparison is
// case-insensitive to match the lower-cased list stored at link creation.
func extensionAllowed(allow []string, name string) bool {
	if len(allow) == 0 {
		return true
	}
	ext := strings.ToLower(filepath.Ext(name))
	if ext == "" {
		return false
	}
	for _, allowed := range allow {
		if ext == allowed {
			return true
		}
	}
	return false
}
