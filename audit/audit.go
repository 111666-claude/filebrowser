// Package audit implements a bounded, concurrency-safe audit log of
// successful mutating requests.
//
// The store is an in-memory ring buffer: once its capacity is reached the
// oldest entries are evicted, so audit retention can never grow without bound.
// It is intentionally storage-agnostic — the HTTP layer records one Entry per
// successfully committed request and queries it with Filter.
package audit

import (
	"path"
	"strings"
	"sync"
	"time"
)

// Action identifies the kind of audited operation. The values are part of the
// HTTP API contract (the action query parameter and Entry.Action JSON field).
type Action string

const (
	// ActionMove is a successful rename/move (PATCH /api/resources with
	// action=rename), including recursive moves of directories.
	ActionMove Action = "move"
	// ActionDelete is a successful deletion (DELETE /api/resources/...),
	// including recursive deletes of directories.
	ActionDelete Action = "delete"
	// ActionShareRevoke is a successful share revocation
	// (DELETE /api/share/<hash>).
	ActionShareRevoke Action = "share_revoke"
)

// Result is the outcome of an audited request. Only successful commits are
// ever recorded, so every entry carries ResultSuccess; failed attempts are
// deliberately never written here.
type Result string

const ResultSuccess Result = "success"

const (
	// DefaultCapacity is the maximum number of entries retained by a store
	// created with NewStore(0).
	DefaultCapacity = 10000
	// DefaultLimit is the page size used when a query does not specify one.
	DefaultLimit = 100
	// MaxLimit bounds a single query page so a caller cannot force a large
	// response.
	MaxLimit = 1000
)

// Entry is one audited, successfully committed request.
type Entry struct {
	// ID is the monotonically increasing, insertion-order sequence number.
	ID uint64 `json:"id"`
	// Time is when the entry was recorded (UTC).
	Time time.Time `json:"time"`
	// UserID and Username identify the authenticated operator.
	UserID   uint   `json:"userID"`
	Username string `json:"username"`
	// Action is the normalized operation kind.
	Action Action `json:"action"`
	// Path is the normalized, scope-relative target path (slash separated,
	// leading "/", cleaned).
	Path string `json:"path"`
	// Destination is the normalized move target; empty for other actions.
	Destination string `json:"destination,omitempty"`
	// Result is always "success" for stored entries.
	Result Result `json:"result"`
	// RequestID ties the entry to one HTTP request (and to the
	// X-Request-ID response header / server logs).
	RequestID string `json:"requestID"`
	// Affected is the number of filesystem nodes (including the target
	// itself and every recursively removed/moved entry) or records affected
	// by this single request. For a single-file operation it is 1; for a
	// recursive directory operation it is the real tree size.
	Affected int `json:"affected"`
	// IP is the client address as seen by the server, when available.
	IP string `json:"ip,omitempty"`
}

// Filter selects entries for a query. Zero values mean "no constraint".
type Filter struct {
	UserID   uint
	Username string
	Action   Action
	Start    time.Time // inclusive lower bound on Entry.Time
	End      time.Time // inclusive upper bound on Entry.Time
	Limit    int
	Offset   int
	// Desc returns the page newest-first when true; otherwise oldest-first.
	Desc bool
}

// Store is a bounded ring buffer of Entry values. All methods are safe for
// concurrent use.
type Store struct {
	mu     sync.RWMutex
	cap    int
	nextID uint64
	ring   []*Entry
	head   int // index of the oldest live entry in ring
	size   int // number of live entries (<= cap)
}

// NewStore creates a Store retaining at most capacity entries. A non-positive
// capacity falls back to DefaultCapacity.
func NewStore(capacity int) *Store {
	if capacity <= 0 {
		capacity = DefaultCapacity
	}
	return &Store{
		cap:  capacity,
		ring: make([]*Entry, capacity),
	}
}

// Capacity returns the configured retention bound.
func (s *Store) Capacity() int {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.cap
}

// Len returns the number of currently retained entries.
func (s *Store) Len() int {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.size
}

// Record appends e to the ring, assigning ID and Time when unset. It returns
// the stored entry. Once the capacity is reached the oldest entry is evicted.
func (s *Store) Record(e *Entry) *Entry {
	if e == nil {
		return nil
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	s.nextID++
	e.ID = s.nextID
	if e.Time.IsZero() {
		e.Time = time.Now().UTC()
	} else {
		e.Time = e.Time.UTC()
	}
	if e.Result == "" {
		e.Result = ResultSuccess
	}

	if s.size < s.cap {
		s.ring[(s.head+s.size)%s.cap] = e
		s.size++
	} else {
		// Ring is full: overwrite the oldest slot and advance the head.
		s.ring[s.head] = e
		s.head = (s.head + 1) % s.cap
	}
	return e
}

// chronological returns the live entries oldest-first. The caller must hold
// at least the read lock.
func (s *Store) chronological() []*Entry {
	out := make([]*Entry, 0, s.size)
	for i := 0; i < s.size; i++ {
		out = append(out, s.ring[(s.head+i)%s.cap])
	}
	return out
}

func matches(e *Entry, f Filter) bool {
	if f.UserID != 0 && e.UserID != f.UserID {
		return false
	}
	if f.Username != "" && e.Username != f.Username {
		return false
	}
	if f.Action != "" && e.Action != f.Action {
		return false
	}
	if !f.Start.IsZero() && e.Time.Before(f.Start) {
		return false
	}
	if !f.End.IsZero() && e.Time.After(f.End) {
		return false
	}
	return true
}

// NormalizeLimit clamps a query page size into [1, MaxLimit], defaulting to
// DefaultLimit when n is non-positive.
func NormalizeLimit(n int) int {
	if n <= 0 {
		return DefaultLimit
	}
	if n > MaxLimit {
		return MaxLimit
	}
	return n
}

// NormalizeOffset clamps a query offset to a non-negative value.
func NormalizeOffset(n int) int {
	if n < 0 {
		return 0
	}
	return n
}

// Query returns the page of entries matching f and the total number of
// matching entries currently retained (before pagination). The returned page
// is ordered according to f.Desc.
func (s *Store) Query(f Filter) ([]*Entry, int) {
	f.Limit = NormalizeLimit(f.Limit)
	f.Offset = NormalizeOffset(f.Offset)

	s.mu.RLock()
	all := s.chronological()
	s.mu.RUnlock()

	matched := make([]*Entry, 0)
	for _, e := range all {
		if matches(e, f) {
			matched = append(matched, e)
		}
	}
	total := len(matched)

	if f.Desc {
		for i, j := 0, len(matched)-1; i < j; i, j = i+1, j-1 {
			matched[i], matched[j] = matched[j], matched[i]
		}
	}

	if f.Offset >= total {
		return []*Entry{}, total
	}
	end := f.Offset + f.Limit
	if end > total {
		end = total
	}
	return matched[f.Offset:end], total
}

// NormalizePath canonicalizes a scope-relative web path: backslashes are not
// treated as separators (URL paths use "/"), leading slashes are added and
// "." / ".." segments are cleaned so the recorded path is stable.
func NormalizePath(p string) string {
	p = strings.TrimSpace(p)
	if p == "" {
		return "/"
	}
	return path.Clean("/" + strings.TrimPrefix(p, "/"))
}

// ParseAction maps the API's action values and common aliases to a normalized
// Action. Unknown values yield "" so the caller can reject or ignore them.
func ParseAction(raw string) Action {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", "all":
		return ""
	case string(ActionMove), "moved", "rename", "renamed":
		return ActionMove
	case string(ActionDelete), "deleted", "remove", "removed", "rm":
		return ActionDelete
	case string(ActionShareRevoke), "share-revoke", "sharerevoke",
		"share_delete", "share-delete", "share-deleted", "revoke", "revoked",
		"unshare":
		return ActionShareRevoke
	default:
		return Action(strings.ToLower(strings.TrimSpace(raw)))
	}
}
