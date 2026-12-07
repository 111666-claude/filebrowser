package share

import (
	"errors"
	"fmt"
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
}

// NewStorage creates a share links storage from a backend.
func NewStorage(back StorageBackend) *Storage {
	return &Storage{back: back}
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

// RenamePaths rewrites share links whose Path exactly equals a key of mapping
// to the mapped path, so a share follows its file to the name the batch
// rename gave it.
//
// The mapping may contain cycles (A->B together with B->A for a swap). A
// direct key-by-key Save would make the second lookup by Path collect both
// the original B link and the A link just rewritten to B. The rewrite is
// therefore done in two phases: every affected link is first moved to a
// unique placeholder path, then to its final mapped path.
func (s *Storage) RenamePaths(mapping map[string]string, userID uint) error {
	if len(mapping) == 0 {
		return nil
	}

	links, err := s.FindByUserID(userID)
	if err != nil && !errors.Is(err, fberrors.ErrNotExist) {
		return err
	}

	type pending struct {
		link        *Link
		oldPath     string
		placeholder string
	}
	pendingLinks := make([]pending, 0, len(mapping))
	for _, link := range links {
		newPath, ok := mapping[link.Path]
		if !ok || newPath == link.Path {
			continue
		}
		pendingLinks = append(pendingLinks, pending{
			link:        link,
			oldPath:     link.Path,
			placeholder: fmt.Sprintf("/.fb-batch-share-%d-%d", time.Now().UnixNano(), len(pendingLinks)),
		})
	}
	if len(pendingLinks) == 0 {
		return nil
	}

	// Phase 1: park every affected link at a unique placeholder.
	for i := range pendingLinks {
		p := &pendingLinks[i]
		p.link.Path = p.placeholder
		if err := s.Save(p.link); err != nil {
			p.link.Path = p.oldPath
			return fmt.Errorf("move share %s to placeholder: %w", p.oldPath, err)
		}
	}

	// Phase 2: assign the final paths.
	var errs []error
	for i := range pendingLinks {
		p := &pendingLinks[i]
		finalPath := mapping[p.oldPath]
		p.link.Path = finalPath
		if err := s.Save(p.link); err != nil {
			errs = append(errs, fmt.Errorf("rename share %s -> %s: %w", p.oldPath, finalPath, err))
			// Leave the link at its placeholder rather than a wrong path.
			p.link.Path = p.placeholder
			_ = s.Save(p.link)
		}
	}
	return errors.Join(errs...)
}
