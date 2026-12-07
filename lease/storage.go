package lease

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	fberrors "github.com/filebrowser/filebrowser/v2/errors"
)

// StorageBackend is the interface to implement for a lease storage.
type StorageBackend interface {
	All() ([]*Lease, error)
	Get(key string) (*Lease, error)
	Save(l *Lease) error
	Delete(key string) error
}

// Storage keeps the active editing leases.
//
// Every operation that reads a lease and then writes it back runs under a
// single lock, so an acquire, a renew, a release and a rename cannot interleave
// halfway. The lock also covers the filesystem operation of a rename (through
// MoveLeases), which is what makes a lease acquisition racing with a rename
// resolve to exactly one winner instead of both.
type Storage struct {
	back StorageBackend

	// mu guards the read-modify-write cycles against concurrent acquires,
	// renewals, releases and renames within this process. It is per-process, not
	// per-node: a multi-instance deployment sharing one bolt file serializes
	// writes at the database level, but the check-and-move in MoveLeases remains
	// best-effort there.
	mu sync.Mutex

	// Now lets tests freeze the clock. Nil means time.Now.
	Now func() time.Time
}

// NewStorage creates a lease storage from a backend.
func NewStorage(back StorageBackend) *Storage {
	return &Storage{back: back}
}

func (s *Storage) now() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now()
}

// all returns every live lease, pruning expired ones as it goes. Callers must
// hold s.mu.
func (s *Storage) all() ([]*Lease, error) {
	list, err := s.back.All()
	if errors.Is(err, fberrors.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}

	now := s.now()
	live := make([]*Lease, 0, len(list))
	for _, l := range list {
		if l.Expired(now) {
			if err := s.back.Delete(l.Key); err != nil {
				return nil, err
			}
			continue
		}
		live = append(live, l)
	}

	return live, nil
}

// Get returns the live lease for key, or ErrNotExist if there is none.
func (s *Storage) Get(key string) (*Lease, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	l, err := s.back.Get(key)
	if errors.Is(err, fberrors.ErrNotExist) {
		return nil, fberrors.ErrNotExist
	}
	if err != nil {
		return nil, err
	}

	if l.Expired(s.now()) {
		if err := s.back.Delete(key); err != nil {
			return nil, err
		}
		return nil, fberrors.ErrNotExist
	}

	return l, nil
}

// within reports whether key names base itself or lies below it.
func within(key, base string) bool {
	return key == base || strings.HasPrefix(key, base+string(filepath.Separator))
}

// Conflicts reports whether a live lease held by someone other than holderID
// would be violated by operating on key. With descendants set, a lease anywhere
// below key also counts, which is what a delete, move or overwrite of a whole
// subtree has to honour. With it unset, only an exact lease on key blocks — the
// case of saving a single file — so a lease on a sibling or child does not stop
// a direct write to that file.
func (s *Storage) Conflicts(key string, holderID uint, descendants bool) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	list, err := s.all()
	if err != nil {
		return false, err
	}

	return conflictsWith(list, key, holderID, descendants), nil
}

func conflictsWith(list []*Lease, key string, holderID uint, descendants bool) bool {
	for _, l := range list {
		if l.HolderID == holderID {
			continue
		}
		// l.Key is the checked-out file. An operation on base violates the
		// lease when it names that file (base == l.Key) or, with descendants
		// set, when it covers the tree the file lives in (base is an ancestor
		// of l.Key).
		if key == l.Key || (descendants && within(l.Key, key)) {
			return true
		}
	}

	return false
}

// Acquire takes an editing lease on key for holderID.
//
// A live lease held by someone else yields ErrLocked. A lease held by the same
// user is refreshed and re-bound to the supplied version, which is what makes a
// re-acquire after an interrupted session harmless. An expired lease is simply
// replaced.
//
// verify, when non-nil, runs under the same lock as the check-and-save. It lets
// the caller confirm that the file still exists with the expected revision at
// the instant the lease is recorded, closing the window in which the file could
// be renamed or overwritten between the caller's stat and the acquire.
func (s *Storage) Acquire(key, path string, holderID uint, holder, version string, duration time.Duration, verify func() (string, error)) (*Lease, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if verify != nil {
		actual, err := verify()
		if err != nil {
			if errors.Is(err, fberrors.ErrNotExist) || os.IsNotExist(err) {
				return nil, fberrors.ErrLeaseFileMissing
			}
			return nil, err
		}
		if actual != version {
			return nil, fberrors.ErrLeaseVersionMismatch
		}
	}
	now := s.now()
	expires := now.Add(duration)

	current, err := s.back.Get(key)
	switch {
	case err != nil && !errors.Is(err, fberrors.ErrNotExist):
		return nil, err
	case err == nil && !current.Expired(now) && current.HolderID != holderID:
		return nil, fberrors.ErrLocked
	case err == nil && !current.Expired(now):
		// A live lease held by the same user is refreshed and re-bound to the
		// supplied version. Re-binding is safe precisely because the holder is
		// the only one who can write the file underneath the lease: the version
		// it supplies is the one it just read or wrote.
		current.Path = path
		current.Holder = holder
		current.Version = version
		current.ExpiresAt = expires.UnixNano()
		if err := s.back.Save(current); err != nil {
			return nil, err
		}
		return current, nil
	}

	l := &Lease{
		Key:       key,
		Path:      path,
		HolderID:  holderID,
		Holder:    holder,
		Version:   version,
		CreatedAt: now.UnixNano(),
		ExpiresAt: expires.UnixNano(),
	}
	if err := s.back.Save(l); err != nil {
		return nil, err
	}
	return l, nil
}

// Renew extends a lease after verifying both the holder and the version the
// lease was issued for. Any mismatch is refused rather than silently
// re-assigned, so a stale client cannot take over an edited file.
func (s *Storage) Renew(key string, holderID uint, version string, duration time.Duration) (*Lease, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	l, err := s.back.Get(key)
	if errors.Is(err, fberrors.ErrNotExist) {
		return nil, fberrors.ErrNotExist
	}
	if err != nil {
		return nil, err
	}

	now := s.now()
	if l.Expired(now) {
		if err := s.back.Delete(key); err != nil {
			return nil, err
		}
		return nil, fberrors.ErrNotExist
	}
	if l.HolderID != holderID {
		return nil, fberrors.ErrLeaseHolderMismatch
	}
	if l.Version != version {
		return nil, fberrors.ErrLeaseVersionMismatch
	}

	l.ExpiresAt = now.Add(duration).UnixNano()
	if err := s.back.Save(l); err != nil {
		return nil, err
	}
	return l, nil
}

// Release drops a lease after verifying both the holder and the version. The
// holder must be able to prove which revision it is giving up, so a release
// meant for an earlier version cannot free a lease that has moved on.
func (s *Storage) Release(key string, holderID uint, version string) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	l, err := s.back.Get(key)
	if errors.Is(err, fberrors.ErrNotExist) {
		return fberrors.ErrNotExist
	}
	if err != nil {
		return err
	}

	if l.Expired(s.now()) {
		// Expired leases are already gone for everyone; deleting is enough.
		return s.back.Delete(key)
	}
	if l.HolderID != holderID {
		return fberrors.ErrLeaseHolderMismatch
	}
	if l.Version != version {
		return fberrors.ErrLeaseVersionMismatch
	}

	return s.back.Delete(key)
}

// AdoptVersion moves the lease's recorded version to the revision the holder
// just wrote, so that the claim follows the file through the holder's own
// edits. It is a no-op when there is no live lease held by holderID.
func (s *Storage) AdoptVersion(key string, holderID uint, version string) {
	s.mu.Lock()
	defer s.mu.Unlock()

	l, err := s.back.Get(key)
	if err != nil || l.Expired(s.now()) || l.HolderID != holderID {
		return
	}

	l.Version = version
	_ = s.back.Save(l)
}

// MoveLeases checks that neither srcKey nor dstKey (nor anything below them) is
// leased by another user, runs move under the same lock, and then re-keys the
// leases that lived under srcKey so the claim follows the renamed file or
// directory instead of dangling at its old name.
func (s *Storage) MoveLeases(srcKey, dstKey string, holderID uint, move func() error) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	list, err := s.all()
	if err != nil {
		return err
	}

	for _, l := range list {
		if l.HolderID == holderID {
			continue
		}
		// A lease blocks the move when the move touches the checked-out path:
		// its key is under src, src lands on top of it, or dst (when it exists)
		// lands on top of src and would replace the tree the lease lives in.
		if within(l.Key, srcKey) || within(dstKey, l.Key) || within(l.Key, dstKey) {
			return fberrors.ErrLocked
		}
	}

	if err := move(); err != nil {
		return err
	}

	for _, l := range list {
		if !within(l.Key, srcKey) {
			continue
		}
		oldKey := l.Key
		l.Key = dstKey + strings.TrimPrefix(oldKey, srcKey)
		if err := s.back.Delete(oldKey); err != nil && !errors.Is(err, fberrors.ErrNotExist) {
			return err
		}
		if err := s.back.Save(l); err != nil {
			return err
		}
	}

	return nil
}

// Forget drops every lease on key or below it. It is called once a file or
// directory has been deleted: the key no longer names anything, so the claim
// cannot be honoured at that path any more.
func (s *Storage) Forget(key string) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	list, err := s.all()
	if err != nil {
		return err
	}

	for _, l := range list {
		if within(l.Key, key) {
			if err := s.back.Delete(l.Key); err != nil {
				return err
			}
		}
	}

	return nil
}
