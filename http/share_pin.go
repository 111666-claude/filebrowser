package fbhttp

import (
	"bytes"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"io"
	"net/http"

	fberrors "github.com/filebrowser/filebrowser/v2/errors"
	"github.com/filebrowser/filebrowser/v2/files"
	"github.com/filebrowser/filebrowser/v2/share"
)

// verifyPinnedShare opens the shared file and proves, before any response byte
// is written, that its current content is exactly the version the link was
// created for. It returns an immutable snapshot of those bytes. Every download
// is served from that snapshot rather than from the live path, so a same-name
// replacement, move or deletion — even one landing while the transfer is in
// flight — cannot change a single response byte.
//
// Holding the bytes in memory is the deliberate cost of pinning: it is the
// only way to guarantee the audited version stays available after the owner
// removes or overwrites its source. Unpinned and directory shares keep their
// original, streaming behaviour and never take this path.
func verifyPinnedShare(link *share.Link, file *files.FileInfo) ([]byte, error) {
	fd, err := file.Fs.Open(file.Path)
	if err != nil {
		return nil, fberrors.ErrShareVersionInvalid
	}
	defer fd.Close()

	info, err := fd.Stat()
	if err != nil {
		return nil, fberrors.ErrShareVersionInvalid
	}

	// Cheap rejection for the common replacement case: a file of a different
	// length cannot share the pinned digest.
	if info.IsDir() || info.Size() != link.PinnedSize {
		return nil, fberrors.ErrShareVersionInvalid
	}

	snapshot := make([]byte, info.Size())
	if _, err := io.ReadFull(fd, snapshot); err != nil {
		return nil, fberrors.ErrShareVersionInvalid
	}

	sum := sha256.Sum256(snapshot)
	if subtle.ConstantTimeCompare([]byte(hex.EncodeToString(sum[:])), []byte(link.PinnedHash)) != 1 {
		return nil, fberrors.ErrShareVersionInvalid
	}

	return snapshot, nil
}

// servePinnedFile streams a version-pinned file entirely from the immutable
// snapshot taken in verifyPinnedShare. Because the bytes never come from the
// mutable source path, an in-place O_TRUNC overwrite, a rename or a deletion
// during the transfer cannot alter, truncate or splice the response.
//
// ServeContent is reused so Range, resume and conditional-request handling are
// identical to ordinary downloads; bytes.Reader supplies the seekable,
// immutable content and the pinned file's name/modtime drive the headers.
//
// A replacement that writes byte-identical content keeps the same digest,
// which is correct: the pin identifies content, not an inode.
func servePinnedFile(w http.ResponseWriter, r *http.Request, file *files.FileInfo, snapshot []byte) (int, error) {
	setContentDisposition(w, r, file)
	w.Header().Add("Content-Security-Policy", `script-src 'none';`)
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Cache-Control", "private")

	http.ServeContent(w, r, file.Name, file.ModTime, bytes.NewReader(snapshot))
	return 0, nil
}
