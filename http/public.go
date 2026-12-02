package fbhttp

import (
	"crypto/subtle"
	"errors"
	"net/http"
	"net/url"
	"path"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/filebrowser/filebrowser/v2/files"
	"github.com/filebrowser/filebrowser/v2/share"
	"golang.org/x/crypto/bcrypt"
)

var withHashFile = func(fn handleFunc) handleFunc {
	return func(w http.ResponseWriter, r *http.Request, d *data) (int, error) {
		id, ifPath := ifPathWithName(r)
		link, err := d.store.Share.GetByHash(id)
		if err != nil {
			return errToStatus(err), err
		}

		status, err := authenticateShareRequest(r, link)
		if status != 0 || err != nil {
			return status, err
		}

		user, err := d.store.Users.Get(d.server.Root, d.server.FollowExternalSymlinks, link.UserID)
		if err != nil {
			return errToStatus(err), err
		}

		if !user.Perm.Share || !user.Perm.Download {
			return http.StatusForbidden, nil
		}

		d.user = user
		d.shareLink = link

		file, err := files.NewFileInfo(&files.FileOptions{
			Fs:         d.user.Fs,
			Path:       link.Path,
			Modify:     d.user.Perm.Modify,
			Expand:     false,
			ReadHeader: d.server.TypeDetectionByHeader,
			CalcImgRes: d.server.TypeDetectionByHeader,
			Checker:    d,
			Token:      link.Token,
		})
		if err != nil {
			return errToStatus(err), err
		}

		// share base path. Canonicalized because it roots both the rebased
		// filesystem and checkerPrefix below, and a stored path that is not
		// "/"-separated would make the two disagree on Windows.
		basePath := slashClean(link.Path)

		// file relative path
		filePath := ""

		if file.IsDir {
			filePath = ifPath
		}

		// set fs root to the shared file/folder. Unless external symlinks are
		// explicitly allowed, this is a ScopedFs (not a bare BasePathFs) so the
		// share is also symlink-confined: a link inside the shared subtree that
		// points elsewhere in the owner's scope — outside the share — must not be
		// followed.
		d.user.Fs = files.NewFs(d.user.Fs, basePath, d.server.FollowExternalSymlinks)

		// the filesystem is now rebased onto basePath, so paths handed to the
		// rule checker are relative to it. Resolve them back to the user's
		// original scope so deny rules below the share root keep applying.
		d.checkerPrefix = basePath

		file, err = files.NewFileInfo(&files.FileOptions{
			Fs:      d.user.Fs,
			Path:    filePath,
			Modify:  d.user.Perm.Modify,
			Expand:  true,
			Checker: d,
			Token:   link.Token,
		})
		if err != nil {
			return errToStatus(err), err
		}

		if file.IsDir {
			// extract name from the last directory in the path
			name := filepath.Base(strings.TrimRight(link.Path, string(filepath.Separator)))
			file.Name = name
		}

		d.raw = file
		return fn(w, r, d)
	}
}

// ref to https://github.com/filebrowser/filebrowser/pull/727
// `/api/public/dl/MEEuZK-v/file-name.txt` for old browsers to save file with correct name
func ifPathWithName(r *http.Request) (id, filePath string) {
	pathElements := strings.Split(r.URL.Path, "/")
	// prevent maliciously constructed parameters like `/api/public/dl/XZzCDnK2_not_exists_hash_name`
	// len(pathElements) will be 1, and golang will panic `runtime error: index out of range`

	switch len(pathElements) {
	case 1:
		return r.URL.Path, "/"
	default:
		// Public share routes do not pass through withUser, so canonicalize the
		// share-relative path here instead.
		return pathElements[0], slashClean(path.Join(pathElements[1:]...))
	}
}

var publicShareHandler = withHashFile(func(w http.ResponseWriter, r *http.Request, d *data) (int, error) {
	file := d.raw.(*files.FileInfo)

	if file.IsDir {
		file.Sorting = files.Sorting{By: "name", Asc: false}
		file.ApplySort()
		return renderJSON(w, r, file)
	}

	return renderJSON(w, r, file)
})

var publicDlHandler = withHashFile(func(w http.ResponseWriter, r *http.Request, d *data) (int, error) {
	file := d.raw.(*files.FileInfo)

	// Claim a download slot before the transfer starts. An exhausted link is
	// rejected here, so a client cannot even begin a transfer it is not
	// entitled to. The slot only becomes a counted download once the body has
	// actually been delivered; a failed transfer releases it.
	link, err := d.store.Share.ClaimDownload(d.shareLink.Hash)
	if err != nil {
		return errToStatus(err), err
	}

	counter := &downloadCounter{ResponseWriter: w}
	var status int
	var handlerErr error
	if file.IsDir {
		status, handlerErr = rawDirHandler(counter, r, d, file)
	} else {
		status, handlerErr = rawFileHandler(counter, r, file)
	}

	// A download counts as successful only when the handler reported no error,
	// no write to the client failed, and the response delivered everything it
	// announced. A client that disconnects mid-body leaves the counter short,
	// and a server-side read error surfaces as a handler error; both release
	// the slot instead of consuming it. Conditional (304) responses carry no
	// body and are not counted either.
	if handlerErr == nil && status < http.StatusBadRequest && counter.completed() {
		if err := d.store.Share.CommitDownload(link.Hash); err != nil {
			return http.StatusInternalServerError, err
		}
	} else {
		d.store.Share.ReleaseDownload(link.Hash)
	}

	return status, handlerErr
})

// downloadCounter observes a public download so the share handler can tell a
// completed transfer from one that failed. Counting every Write (rather than
// relying on an io.ReaderFrom fast path) is what makes a short body detectable.
type downloadCounter struct {
	http.ResponseWriter
	status      int
	written     int64
	writeError  bool
	wroteHeader bool
}

func (c *downloadCounter) WriteHeader(status int) {
	c.status = status
	c.wroteHeader = true
	c.ResponseWriter.WriteHeader(status)
}

func (c *downloadCounter) Write(p []byte) (int, error) {
	if !c.wroteHeader && c.status == 0 {
		// Track the implicit 200 net/http writes before the first Write.
		c.status = http.StatusOK
	}
	n, err := c.ResponseWriter.Write(p)
	c.written += int64(n)
	if err != nil {
		c.writeError = true
	}
	return n, err
}

// Unwrap lets http.NewResponseController reach the underlying writer so
// Flush, deadlines and other optional capabilities keep working through the
// wrapper.
func (c *downloadCounter) Unwrap() http.ResponseWriter {
	return c.ResponseWriter
}

// completed reports whether the response announced a body and delivered all of
// it. The expected length is taken from the Content-Length the handler set: for
// a file this covers plain and range requests alike; for a streamed directory
// archive there is no Content-Length, so any delivered byte means the archive
// was written out.
func (c *downloadCounter) completed() bool {
	if c.writeError {
		return false
	}
	if c.status != 0 && (c.status < http.StatusOK || c.status >= http.StatusMultipleChoices || c.status == http.StatusNotModified) {
		return false
	}

	expected := int64(-1)
	if cl := c.Header().Get("Content-Length"); cl != "" {
		parsed, err := strconv.ParseInt(cl, 10, 64)
		if err == nil {
			expected = parsed
		}
	}

	if expected < 0 {
		return c.written > 0
	}
	return c.written >= expected
}

func authenticateShareRequest(r *http.Request, l *share.Link) (int, error) {
	if l.PasswordHash == "" {
		return 0, nil
	}

	if subtle.ConstantTimeCompare([]byte(r.URL.Query().Get("token")), []byte(l.Token)) == 1 {
		return 0, nil
	}

	password := r.Header.Get("X-SHARE-PASSWORD")
	password, err := url.QueryUnescape(password)
	if err != nil {
		return 0, err
	}
	if password == "" {
		return http.StatusUnauthorized, nil
	}
	if err := bcrypt.CompareHashAndPassword([]byte(l.PasswordHash), []byte(password)); err != nil {
		if errors.Is(err, bcrypt.ErrMismatchedHashAndPassword) {
			return http.StatusUnauthorized, nil
		}
		return 0, err
	}

	return 0, nil
}

func healthHandler(w http.ResponseWriter, _ *http.Request) {
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(`{"status":"OK"}`))
}
