package fbhttp

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	fberrors "github.com/filebrowser/filebrowser/v2/errors"
	"github.com/filebrowser/filebrowser/v2/lease"
)

// checkoutRequest is the body accepted by the checkout endpoints. Version is
// the ETag the client last observed for the file; it is required when
// acquiring and must match the lease's recorded version when renewing or
// releasing. Duration is an optional lease length in seconds.
type checkoutRequest struct {
	Version  string `json:"version"`
	Duration int64  `json:"duration"`
}

// maxCheckoutDuration caps a client-requested lease so a lease can never be
// turned into a long-lived lock. It is deliberately short: the point of the
// lease is to hold an editing claim briefly, not to reserve a file.
const maxCheckoutDuration = time.Hour

func leaseEnabled(d *data) bool {
	return d.server.EnableFileCheckout
}

// fileVersionFromInfo builds the opaque revision token carried by a checkout.
// It has the same shape as the ETag the write handlers already emit, so clients
// can feed the ETag they read straight back as the version.
func fileVersionFromInfo(modTime time.Time, size int64) string {
	return fmt.Sprintf(`"%x%x"`, modTime.UnixNano(), size)
}

// leaseKey returns the on-disk identity a lease is stored under. Resolving to
// the full path means two users whose scopes expose the same physical file
// contend for the same lease rather than each holding one on their own virtual
// view of it. On a case-insensitive filesystem the key is folded so that paths
// differing only in case map to the same file.
func leaseKey(d *data, path string) string {
	key := filepath.Clean(d.user.FullPath(slashClean(path)))
	if d.server.CaseInsensitiveFs {
		key = strings.ToLower(key)
	}
	return key
}

// leaseView is the client-facing projection of a lease. It drops Key, which is
// an absolute on-disk path the client does not need and should not learn.
type leaseView struct {
	Path      string `json:"path"`
	HolderID  uint   `json:"holderID"`
	Holder    string `json:"holder"`
	Version   string `json:"version"`
	CreatedAt int64  `json:"createdAt"`
	ExpiresAt int64  `json:"expiresAt"`
}

func leaseViewOf(l *lease.Lease) leaseView {
	return leaseView{
		Path:      l.Path,
		HolderID:  l.HolderID,
		Holder:    l.Holder,
		Version:   l.Version,
		CreatedAt: l.CreatedAt,
		ExpiresAt: l.ExpiresAt,
	}
}

func leaseDuration(req *checkoutRequest) time.Duration {
	if req.Duration <= 0 {
		return lease.DefaultDuration
	}

	d := time.Duration(req.Duration) * time.Second
	if d > maxCheckoutDuration {
		d = maxCheckoutDuration
	}
	return d
}

// currentVersion returns the file's revision token, or ErrNotExist when the
// path is not a regular file.
func currentVersion(d *data, path string) (string, error) {
	info, err := d.user.Fs.Stat(path)
	if err != nil {
		return "", err
	}
	if info.IsDir() {
		return "", fberrors.ErrIsDirectory
	}
	return fileVersionFromInfo(info.ModTime(), info.Size()), nil
}

// denyIfCheckedOut reports whether path — or, with descendants set, anything
// below it — is checked out by a different user. A feature-disabled server and
// a path with no lease both behave exactly as before: the check is skipped.
func denyIfCheckedOut(d *data, path string, descendants bool) (int, error) {
	if !leaseEnabled(d) {
		return 0, nil
	}

	conflict, err := d.store.Leases.Conflicts(leaseKey(d, path), d.user.ID, descendants)
	if err != nil {
		return http.StatusInternalServerError, err
	}
	if conflict {
		return http.StatusLocked, fberrors.ErrLocked
	}

	return 0, nil
}

// adoptLeaseVersion updates the writer's own lease after it has changed the
// file, so the lease follows the holder's edits instead of immediately
// expiring its version check.
func adoptLeaseVersion(d *data, path string, info os.FileInfo) {
	if !leaseEnabled(d) || info == nil {
		return
	}

	d.store.Leases.AdoptVersion(leaseKey(d, path), d.user.ID, fileVersionFromInfo(info.ModTime(), info.Size()))
}

func decodeCheckoutRequest(r *http.Request) (*checkoutRequest, error) {
	req := &checkoutRequest{}
	if r.Body == nil {
		return req, nil
	}

	if err := json.NewDecoder(http.MaxBytesReader(nil, r.Body, 1<<20)).Decode(req); err != nil {
		return nil, err
	}
	return req, nil
}

// resourceCheckoutStatusHandler reports the live lease on a path, if any.
var resourceCheckoutStatusHandler = withUser(func(w http.ResponseWriter, r *http.Request, d *data) (int, error) {
	if !leaseEnabled(d) {
		return http.StatusNotFound, nil
	}
	if !d.Check(r.URL.Path) {
		return http.StatusForbidden, nil
	}

	l, err := d.store.Leases.Get(leaseKey(d, r.URL.Path))
	if errors.Is(err, fberrors.ErrNotExist) {
		return http.StatusNoContent, nil
	}
	if err != nil {
		return http.StatusInternalServerError, err
	}

	return renderJSON(w, r, leaseViewOf(l))
})

// resourceCheckoutHandler takes a short-lived exclusive editing lease on a
// file. Everyone keeps read access; only another user's writes, moves and
// deletes are refused while the lease is live.
var resourceCheckoutHandler = withUser(func(w http.ResponseWriter, r *http.Request, d *data) (int, error) {
	if !leaseEnabled(d) {
		return http.StatusNotFound, nil
	}
	if !d.user.Perm.Modify || !d.Check(r.URL.Path) {
		return http.StatusForbidden, nil
	}

	req, err := decodeCheckoutRequest(r)
	if err != nil {
		return http.StatusBadRequest, err
	}
	if req.Version == "" {
		return http.StatusBadRequest, fberrors.ErrInvalidRequestParams
	}

	version, err := currentVersion(d, r.URL.Path)
	if err != nil {
		return errToStatus(err), err
	}
	if req.Version != version {
		return http.StatusPreconditionFailed, fberrors.ErrLeaseVersionMismatch
	}

	// verify re-stats the file under the lease lock, so the version the lease
	// records is the revision that still exists at the moment it is saved. A
	// rename that wins the race is thus visible either to this check or to the
	// rename's own lease check; the two cannot both miss each other.
	verify := func() (string, error) {
		return currentVersion(d, r.URL.Path)
	}

	l, err := d.store.Leases.Acquire(
		leaseKey(d, r.URL.Path),
		displayPath(r.URL.Path),
		d.user.ID,
		d.user.Username,
		version,
		leaseDuration(req),
		verify,
	)
	switch {
	case errors.Is(err, fberrors.ErrIsDirectory):
		return http.StatusBadRequest, err
	case errors.Is(err, fberrors.ErrLeaseFileMissing), errors.Is(err, fberrors.ErrLeaseVersionMismatch), errors.Is(err, fberrors.ErrNotExist):
		return errToStatus(err), err
	case errors.Is(err, fberrors.ErrLocked):
		return http.StatusLocked, err
	case err != nil:
		return http.StatusInternalServerError, err
	}

	w.Header().Set("ETag", version)
	return renderJSON(w, r, leaseViewOf(l))
})

// resourceCheckoutRenewHandler extends a lease after verifying both the holder
// and the version the lease was issued for.
var resourceCheckoutRenewHandler = withUser(func(w http.ResponseWriter, r *http.Request, d *data) (int, error) {
	if !leaseEnabled(d) {
		return http.StatusNotFound, nil
	}
	if !d.user.Perm.Modify || !d.Check(r.URL.Path) {
		return http.StatusForbidden, nil
	}

	req, err := decodeCheckoutRequest(r)
	if err != nil {
		return http.StatusBadRequest, err
	}

	l, err := d.store.Leases.Renew(leaseKey(d, r.URL.Path), d.user.ID, req.Version, leaseDuration(req))
	switch {
	case errors.Is(err, fberrors.ErrNotExist):
		return http.StatusNotFound, err
	case errors.Is(err, fberrors.ErrLeaseHolderMismatch):
		return http.StatusForbidden, err
	case errors.Is(err, fberrors.ErrLeaseVersionMismatch):
		return http.StatusPreconditionFailed, err
	case err != nil:
		return http.StatusInternalServerError, err
	}

	return renderJSON(w, r, leaseViewOf(l))
})

// resourceCheckoutReleaseHandler drops a lease after verifying both the holder
// and the version. It deliberately does not require the Modify permission: a
// user whose rights were revoked must still be able to give up a lease they
// already hold, rather than leave it blocking everyone until it expires.
var resourceCheckoutReleaseHandler = withUser(func(w http.ResponseWriter, r *http.Request, d *data) (int, error) {
	if !leaseEnabled(d) {
		return http.StatusNotFound, nil
	}
	if !d.Check(r.URL.Path) {
		return http.StatusForbidden, nil
	}

	req, err := decodeCheckoutRequest(r)
	if err != nil {
		return http.StatusBadRequest, err
	}

	err = d.store.Leases.Release(leaseKey(d, r.URL.Path), d.user.ID, req.Version)
	switch {
	case errors.Is(err, fberrors.ErrNotExist):
		return http.StatusNotFound, err
	case errors.Is(err, fberrors.ErrLeaseHolderMismatch):
		return http.StatusForbidden, err
	case errors.Is(err, fberrors.ErrLeaseVersionMismatch):
		return http.StatusPreconditionFailed, err
	case err != nil:
		return http.StatusInternalServerError, err
	}

	return http.StatusNoContent, nil
})

// displayPath normalizes a request path for display in a lease record. It never
// affects the key, which is always resolved through the user's filesystem.
func displayPath(path string) string {
	return strings.TrimSuffix(path, "/")
}
