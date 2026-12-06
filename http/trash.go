package fbhttp

import (
	"errors"
	"net/http"
	"time"

	"github.com/filebrowser/filebrowser/v2/trash"
)

// trashClock is the clock handed to the trash manager. Tests replace it with
// a frozen time to exercise retention and expiry deterministically.
var trashClock = time.Now

// trashManager builds the trash manager for the requesting user. The manager
// works on the user's own scoped filesystem, so every operation is confined
// to that user's trash bin.
func (d *data) trashManager() *trash.Manager {
	return &trash.Manager{
		Fs:        d.user.Fs,
		Retention: d.settings.Trash.Retention(),
		FileMode:  d.settings.FileMode,
		DirMode:   d.settings.DirMode,
		Now:       trashClock,
	}
}

// trashListHandler returns the requesting user's trash entries. Listing also
// triggers the lazy cleanup of expired entries.
var trashListHandler = withUser(func(w http.ResponseWriter, r *http.Request, d *data) (int, error) {
	if !d.settings.Trash.Enabled {
		return http.StatusForbidden, nil
	}

	entries, err := d.trashManager().List()
	if err != nil {
		return http.StatusInternalServerError, err
	}

	return renderJSON(w, r, entries)
})

// trashRestoreHandler moves an entry back to its original location. The
// user's permissions and the rules on the destination are re-verified on
// every restore, and anything created at the original path since the
// deletion is never overwritten. Shares deleted together with the file are
// not recreated, so old share links stay dead.
var trashRestoreHandler = withUser(func(w http.ResponseWriter, r *http.Request, d *data) (int, error) {
	if !d.settings.Trash.Enabled {
		return http.StatusForbidden, nil
	}

	// Restoring writes files back into the user's scope: re-verify the write
	// permission instead of relying on the one held at deletion time.
	if !d.user.Perm.Create {
		return http.StatusForbidden, nil
	}

	id := r.URL.Query().Get("id")
	if id == "" {
		return http.StatusBadRequest, nil
	}

	m := d.trashManager()

	entry, err := m.Meta(id)
	if errors.Is(err, trash.ErrNotFound) {
		return http.StatusNotFound, nil
	}
	if err != nil {
		return http.StatusInternalServerError, err
	}

	// Re-check the destination against the current rules, including every
	// descendant a directory restore would land on.
	if !d.CheckRules(entry.Path) {
		return http.StatusForbidden, nil
	}
	if err := checkDescendants(d, m.ContentPath(id), entry.Path); err != nil {
		return errToStatus(err), err
	}

	entry, err = m.Restore(id)
	switch {
	case errors.Is(err, trash.ErrNotFound):
		// Already restored or purged: a retried restore is a safe no-op.
		return http.StatusNotFound, nil
	case errors.Is(err, trash.ErrExpired):
		return http.StatusGone, nil
	case errors.Is(err, trash.ErrConflict):
		return http.StatusConflict, nil
	case err != nil:
		return http.StatusInternalServerError, err
	}

	return renderJSON(w, r, entry)
})

// trashDeleteHandler permanently removes a single trash entry.
var trashDeleteHandler = withUser(func(_ http.ResponseWriter, r *http.Request, d *data) (int, error) {
	if !d.settings.Trash.Enabled {
		return http.StatusForbidden, nil
	}
	if !d.user.Perm.Delete {
		return http.StatusForbidden, nil
	}

	id := r.URL.Query().Get("id")
	if id == "" {
		return http.StatusBadRequest, nil
	}

	// Delete is idempotent: removing an already-gone entry succeeds.
	if err := d.trashManager().Delete(id); err != nil {
		return http.StatusInternalServerError, err
	}

	return http.StatusNoContent, nil
})
