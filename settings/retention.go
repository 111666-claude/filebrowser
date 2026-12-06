package settings

import (
	"path"
	"strings"
	"sync/atomic"
	"time"
)

// RetentionLock is an administrator-set, time-bounded hold placed on a
// directory in a user's scope. While it is active the subtree below Path
// cannot be overwritten, renamed, moved, deleted, or completed through TUS;
// reads are unaffected. A zero ExpiresAt means the lock lasts until an
// administrator removes it.
type RetentionLock struct {
	ID        string    `json:"id"`
	UserID    uint      `json:"userID"`
	Path      string    `json:"path"`
	ExpiresAt time.Time `json:"expiresAt"`
	CreatedBy string    `json:"createdBy"`
	Reason    string    `json:"reason,omitempty"`
}

// Active reports whether the lock still applies at now. A lock stops applying
// at the exact instant it expires, restoring the ordinary rules.
func (l RetentionLock) Active(now time.Time) bool {
	return l.ExpiresAt.IsZero() || now.Before(l.ExpiresAt)
}

// RetentionEvent is an audit record of an administrator changing a retention
// lock. It is append-only from the API's point of view and is persisted with
// the settings so an early release remains attributable after a restart.
type RetentionEvent struct {
	Time          time.Time  `json:"time"`
	Action        string     `json:"action"` // "lock", "extend" or "unlock"
	UserID        uint       `json:"userID"`
	ActorID       uint       `json:"actorID"`
	ActorUsername string     `json:"actorUsername"`
	Path          string     `json:"path"`
	LockID        string     `json:"lockID"`
	ExpiresAt     *time.Time `json:"expiresAt,omitempty"`
	Reason        string     `json:"reason,omitempty"`
	Early         bool       `json:"early,omitempty"`
}

// maxRetentionEvents bounds the audit trail so repeated lock churn cannot grow
// the stored settings without limit. Older events are dropped first.
const maxRetentionEvents = 500

// Retention holds the administrator-managed retention locks and their audit
// trail. Its zero value is empty, so settings written before this feature
// existed keep every directory unlocked.
type Retention struct {
	Locks  []RetentionLock  `json:"locks"`
	Events []RetentionEvent `json:"events"`
}

// Clean normalizes nil slices and prunes the audit trail.
func (r *Retention) Clean() {
	if r.Locks == nil {
		r.Locks = []RetentionLock{}
	}
	if r.Events == nil {
		r.Events = []RetentionEvent{}
	}
	if len(r.Events) > maxRetentionEvents {
		r.Events = r.Events[len(r.Events)-maxRetentionEvents:]
	}
	for i := range r.Locks {
		r.Locks[i].Path = cleanRetentionPath(r.Locks[i].Path)
	}
}

// AddEvent appends an audit record, pruning the oldest one when the bound is
// reached.
func (r *Retention) AddEvent(ev RetentionEvent) {
	r.Events = append(r.Events, ev)
	if len(r.Events) > maxRetentionEvents {
		r.Events = r.Events[len(r.Events)-maxRetentionEvents:]
	}
}

// Relation reports how an active lock relates to p for the given user.
// inside is true when p is the locked directory or below it; ancestor is true
// when p contains a locked directory, meaning an operation on p (delete, or
// a rename/move of p) would remove or relocate the protected subtree. Both can
// be true when p is exactly a locked path.
//
// fold enables the case-insensitive comparison used by the rule checker on
// case-insensitive filesystems, where two spellings name the same directory.
func (r *Retention) Relation(userID uint, p string, fold bool, now time.Time) (inside, ancestor bool) {
	p = cleanRetentionPath(p)
	if fold {
		p = strings.ToLower(p)
	}

	for _, lock := range r.Locks {
		if lock.UserID != userID || !lock.Active(now) {
			continue
		}

		lockPath := cleanRetentionPath(lock.Path)
		if fold {
			lockPath = strings.ToLower(lockPath)
		}

		if p == lockPath || lockPath == "/" || strings.HasPrefix(p, lockPath+"/") {
			inside = true
		}
		if p == "/" || p == lockPath || strings.HasPrefix(lockPath, p+"/") {
			ancestor = true
		}
	}

	return inside, ancestor
}

// ActiveLocks returns the locks that apply to userID at now, newest expiry
// last. It is mainly useful to callers that render the lock list.
func (r *Retention) ActiveLocks(userID uint, now time.Time) []RetentionLock {
	res := make([]RetentionLock, 0, len(r.Locks))
	for _, lock := range r.Locks {
		if lock.UserID == userID && lock.Active(now) {
			res = append(res, lock)
		}
	}
	return res
}

func cleanRetentionPath(p string) string {
	p = strings.ReplaceAll(p, "\\", "/")
	p = "/" + strings.TrimPrefix(p, "/")
	return path.Clean(p)
}

// retentionClock lets the retention evaluation read a frozen clock in tests
// while production uses the wall clock. It is an atomic.Value because the
// read happens on every write request.
var retentionClock atomic.Value

func init() {
	retentionClock.Store(func() time.Time { return time.Now() })
}

// Now returns the current time used to evaluate lock expiry.
func Now() time.Time {
	return retentionClock.Load().(func() time.Time)()
}

// SetClock replaces the clock used to evaluate lock expiry. Passing nil
// restores the wall clock. Callers should restore it after a test.
func SetClock(fn func() time.Time) {
	if fn == nil {
		retentionClock.Store(func() time.Time { return time.Now() })
		return
	}
	retentionClock.Store(fn)
}
