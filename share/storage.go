package share

import (
	"errors"
	"sync"
	"time"

	fberrors "github.com/filebrowser/filebrowser/v2/errors"
)

// StorageBackend is the interface to implement for a share storage.
type StorageBackend interface {
	All() ([]*Link, error)
	FindByUserID(id uint) ([]*Link, error)
	GetByHash(hash string) (*Link, error)
	GetPermanent(path string, id uint) (*Link, error)
	Gets(path string, id uint) ([]*Link, error)
	Save(s *Link) error
	Delete(hash string) error
	DeleteWithPathPrefix(path string, userID uint) error
}

// Storage is a storage.
type Storage struct {
	back StorageBackend

	// mu serializes download-slot bookkeeping so that concurrent requests for
	// the same link cannot both pass the last remaining slot.
	mu sync.Mutex
	// pending tracks claimed but not yet finished downloads per link hash. It
	// is deliberately in memory: a download that was in flight when the
	// process stopped never completed, so it must not keep consuming a slot
	// after a restart. Only successfully finished downloads are persisted,
	// through Link.Downloads.
	pending map[string]int64
}

// NewStorage creates a share links storage from a backend.
func NewStorage(back StorageBackend) *Storage {
	return &Storage{
		back:    back,
		pending: make(map[string]int64),
	}
}

// All wraps a StorageBackend.All.
func (s *Storage) All() ([]*Link, error) {
	links, err := s.back.All()

	if err != nil {
		return nil, err
	}

	for i, link := range links {
		if link.Expire != 0 && link.Expire <= time.Now().Unix() {
			if err := s.Delete(link.Hash); err != nil {
				return nil, err
			}
			links = append(links[:i], links[i+1:]...)
		}
	}

	return links, nil
}

// FindByUserID wraps a StorageBackend.FindByUserID.
func (s *Storage) FindByUserID(id uint) ([]*Link, error) {
	links, err := s.back.FindByUserID(id)

	if err != nil {
		return nil, err
	}

	for i, link := range links {
		if link.Expire != 0 && link.Expire <= time.Now().Unix() {
			if err := s.Delete(link.Hash); err != nil {
				return nil, err
			}
			links = append(links[:i], links[i+1:]...)
		}
	}

	return links, nil
}

// GetByHash wraps a StorageBackend.GetByHash.
func (s *Storage) GetByHash(hash string) (*Link, error) {
	link, err := s.back.GetByHash(hash)
	if err != nil {
		return nil, err
	}

	if link.Expire != 0 && link.Expire <= time.Now().Unix() {
		if err := s.Delete(link.Hash); err != nil {
			return nil, err
		}
		return nil, fberrors.ErrNotExist
	}

	return link, nil
}

// GetPermanent wraps a StorageBackend.GetPermanent
func (s *Storage) GetPermanent(path string, id uint) (*Link, error) {
	return s.back.GetPermanent(path, id)
}

// Gets wraps a StorageBackend.Gets
func (s *Storage) Gets(path string, id uint) ([]*Link, error) {
	links, err := s.back.Gets(path, id)

	if err != nil {
		return nil, err
	}

	for i, link := range links {
		if link.Expire != 0 && link.Expire <= time.Now().Unix() {
			if err := s.Delete(link.Hash); err != nil {
				return nil, err
			}
			links = append(links[:i], links[i+1:]...)
		}
	}

	return links, nil
}

// Save wraps a StorageBackend.Save
func (s *Storage) Save(l *Link) error {
	return s.back.Save(l)
}

// Delete wraps a StorageBackend.Delete
func (s *Storage) Delete(hash string) error {
	return s.back.Delete(hash)
}

func (s *Storage) DeleteWithPathPrefix(path string, userID uint) error {
	return s.back.DeleteWithPathPrefix(path, userID)
}

// ClaimDownload atomically reserves one download slot on the link.
//
// It returns the share when a slot was reserved. It returns ErrNotExist when
// the link is missing or expired, and ErrDownloadLimitReached when the link is
// at its limit once in-flight claims are taken into account. Slots held by
// in-flight downloads are only tracked in memory, so a download interrupted
// by a restart never permanently consumes quota; only CommitDownload
// persists the successful count.
func (s *Storage) ClaimDownload(hash string) (*Link, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	link, err := s.GetByHash(hash)
	if err != nil {
		return nil, err
	}

	if link.IsDownloadExhausted(s.pending[hash]) {
		return nil, fberrors.ErrDownloadLimitReached
	}

	s.pending[hash]++
	return link, nil
}

// CommitDownload records a claimed download as successful. The claim must
// have been made through ClaimDownload beforehand.
func (s *Storage) CommitDownload(hash string) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.pending[hash] <= 0 {
		// No claim to commit: a concurrent ReleaseDownload may have already
		// returned it. Treat it as a no-op instead of double-counting.
		delete(s.pending, hash)
		return nil
	}
	if s.pending[hash] == 1 {
		delete(s.pending, hash)
	} else {
		s.pending[hash]--
	}

	link, err := s.back.GetByHash(hash)
	if err != nil {
		if errors.Is(err, fberrors.ErrNotExist) {
			// The share was deleted while the transfer was running. There is
			// nothing left to account against.
			return nil
		}
		return err
	}

	link.Downloads++

	return s.back.Save(link)
}

// ReleaseDownload returns a claimed slot without counting it, for a transfer
// that failed or was aborted.
func (s *Storage) ReleaseDownload(hash string) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.pending[hash] <= 1 {
		delete(s.pending, hash)
		return
	}
	s.pending[hash]--
}

// InFlight returns the number of downloads currently holding a slot on the
// given link.
func (s *Storage) InFlight(hash string) int64 {
	s.mu.Lock()
	defer s.mu.Unlock()

	return s.pending[hash]
}
