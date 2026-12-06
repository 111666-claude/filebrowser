package fbhttp

import (
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"os"
	"strings"
	"time"

	fberrors "github.com/filebrowser/filebrowser/v2/errors"
	"github.com/filebrowser/filebrowser/v2/files"
	"github.com/filebrowser/filebrowser/v2/settings"
)

// retentionRequest is the body accepted when an administrator places a lock.
type retentionRequest struct {
	UserID    uint   `json:"userID"`
	Path      string `json:"path"`
	ExpiresAt string `json:"expiresAt"` // RFC 3339; empty means until released
	Reason    string `json:"reason"`
}

type retentionResponse struct {
	Locks  []settings.RetentionLock  `json:"locks"`
	Events []settings.RetentionEvent `json:"events"`
}

// retentionListHandler returns the locks and the audit trail. Administrators
// see every user's locks; a non-administrator sees only their own, read-only.
var retentionListHandler = withUser(func(w http.ResponseWriter, r *http.Request, d *data) (int, error) {
	res := &retentionResponse{Events: []settings.RetentionEvent{}}

	for _, lock := range d.settings.Retention.Locks {
		if d.user.Perm.Admin || lock.UserID == d.user.ID {
			res.Locks = append(res.Locks, lock)
		}
	}

	if d.user.Perm.Admin {
		res.Events = d.settings.Retention.Events
	}

	return renderJSON(w, r, res)
})

// retentionPostHandler places or extends a retention lock on a directory.
//
// The target must exist inside the selected user's scope when the lock is
// placed, so a typo cannot silently lock nothing and later match a directory
// that happens to appear. Placing or extending a lock appends an audit entry.
var retentionPostHandler = withAdmin(func(w http.ResponseWriter, r *http.Request, d *data) (int, error) {
	req := &retentionRequest{}
	if err := json.NewDecoder(r.Body).Decode(req); err != nil {
		return http.StatusBadRequest, err
	}

	path := slashClean(req.Path)
	if path == "/" {
		// The scope root would protect everything, including the user's own
		// ability to add new files. Locks are meant for subtrees; refuse root.
		return http.StatusBadRequest, fberrors.ErrInvalidRequestParams
	}

	expiresAt, err := parseExpiresAt(req.ExpiresAt)
	if err != nil {
		return http.StatusBadRequest, err
	}

	user, err := d.store.Users.Get(d.server.Root, d.server.FollowExternalSymlinks, req.UserID)
	if err != nil {
		return errToStatus(err), err
	}

	// Existence is checked through the target user's scoped filesystem, so a
	// lock can only name something that user can actually reach.
	if _, statErr := user.Fs.Stat(path); statErr != nil {
		if os.IsNotExist(statErr) {
			return http.StatusNotFound, fberrors.ErrRetentionPathNotFound
		}
		return errToStatus(statErr), statErr
	}

	now := settings.Now()
	lock := settings.RetentionLock{
		ID:        newRetentionID(),
		UserID:    user.ID,
		Path:      path,
		ExpiresAt: expiresAt,
		CreatedBy: d.user.Username,
		Reason:    req.Reason,
	}

	action := "lock"
	// Re-locking an already locked path extends it rather than stacking two
	// locks that could later diverge.
	for i, existing := range d.settings.Retention.Locks {
		if existing.UserID == user.ID && existing.Path == path && existing.Active(now) {
			lock.ID = existing.ID
			d.settings.Retention.Locks[i] = lock
			action = "extend"
		}
	}
	if action == "lock" {
		d.settings.Retention.Locks = append(d.settings.Retention.Locks, lock)
	}

	d.settings.Retention.AddEvent(settings.RetentionEvent{
		Time:          now,
		Action:        action,
		UserID:        user.ID,
		ActorID:       d.user.ID,
		ActorUsername: d.user.Username,
		Path:          path,
		LockID:        lock.ID,
		ExpiresAt:     nullableTime(expiresAt),
		Reason:        req.Reason,
	})

	if err := d.store.Settings.Save(d.settings); err != nil {
		return errToStatus(err), err
	}

	return renderJSON(w, r, lock)
})

// retentionDeleteHandler releases a lock early. Every release is audited, and
// Early records whether the lock had not yet reached its expiry on its own.
var retentionDeleteHandler = withAdmin(func(w http.ResponseWriter, r *http.Request, d *data) (int, error) {
	id := strings.TrimSuffix(r.URL.Path, "/")
	id = strings.TrimPrefix(id, "/")
	if id == "" {
		return http.StatusBadRequest, nil
	}

	now := settings.Now()
	for i, lock := range d.settings.Retention.Locks {
		if lock.ID != id {
			continue
		}

		d.settings.Retention.Locks = append(d.settings.Retention.Locks[:i], d.settings.Retention.Locks[i+1:]...)
		d.settings.Retention.AddEvent(settings.RetentionEvent{
			Time:          now,
			Action:        "unlock",
			UserID:        lock.UserID,
			ActorID:       d.user.ID,
			ActorUsername: d.user.Username,
			Path:          lock.Path,
			LockID:        lock.ID,
			ExpiresAt:     nullableTime(lock.ExpiresAt),
			Early:         lock.Active(now),
		})

		if err := d.store.Settings.Save(d.settings); err != nil {
			return errToStatus(err), err
		}

		return http.StatusNoContent, nil
	}

	return http.StatusNotFound, fberrors.ErrNotExist
})

func parseExpiresAt(s string) (time.Time, error) {
	if s == "" {
		return time.Time{}, nil
	}
	expiresAt, err := time.Parse(time.RFC3339, s)
	if err != nil || expiresAt.IsZero() {
		// An invalid or zero timestamp would read as "never expires", so a
		// malformed request must fail rather than silently lock forever.
		return time.Time{}, fberrors.ErrInvalidRequestParams
	}
	return expiresAt, nil
}

func nullableTime(t time.Time) *time.Time {
	if t.IsZero() {
		return nil
	}
	return &t
}

func newRetentionID() string {
	b := make([]byte, 12)
	if _, err := rand.Read(b); err != nil {
		// IDs only identify a lock within the settings store; a random read
		// failure is practically impossible and an empty ID is harmless, but
		// avoid panicking over it.
		return ""
	}
	return base64.RawURLEncoding.EncodeToString(b)
}

// retentionAliasLocked resolves path on the on-disk filesystem and reports
// whether it lands in, or on an ancestor of, a locked directory. This closes
// the alias route: a lock is written against a virtual path, but a symlink or
// a differently spelled in-scope path that resolves to the same directory is
// the same protected bytes.
func (d *data) retentionAliasLocked(set *settings.Settings, path string) bool {
	realPath, ok := files.ResolveRealPath(d.user.Fs, path)
	if !ok {
		return false
	}

	now := settings.Now()
	fold := d.server.CaseInsensitiveFs
	for _, lock := range set.Retention.Locks {
		if lock.UserID != d.user.ID || !lock.Active(now) {
			continue
		}
		lockReal, ok := files.ResolveRealPath(d.user.Fs, lock.Path)
		if !ok {
			continue
		}
		if same, inside, ancestor := files.SameRealPath(realPath, lockReal, fold); same || inside || ancestor {
			return true
		}
	}

	return false
}
