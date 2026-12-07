package bolt

import (
	"errors"

	"github.com/asdine/storm/v3"
	"github.com/asdine/storm/v3/q"

	"github.com/filebrowser/filebrowser/v2/delegate"
	fberrors "github.com/filebrowser/filebrowser/v2/errors"
)

type delegateBackend struct {
	db *storm.DB
}

func (s delegateBackend) All() ([]*delegate.Delegation, error) {
	var v []*delegate.Delegation
	err := s.db.All(&v)
	if errors.Is(err, storm.ErrNotFound) {
		return v, fberrors.ErrNotExist
	}

	return v, err
}

func (s delegateBackend) FindByUserID(id uint) ([]*delegate.Delegation, error) {
	var v []*delegate.Delegation
	err := s.db.Select(q.Eq("UserID", id)).Find(&v)
	if errors.Is(err, storm.ErrNotFound) {
		return v, fberrors.ErrNotExist
	}

	return v, err
}

func (s delegateBackend) FindByOwnerID(id uint) ([]*delegate.Delegation, error) {
	var v []*delegate.Delegation
	err := s.db.Select(q.Eq("OwnerID", id)).Find(&v)
	if errors.Is(err, storm.ErrNotFound) {
		return v, fberrors.ErrNotExist
	}

	return v, err
}

func (s delegateBackend) Get(id uint) (*delegate.Delegation, error) {
	var v delegate.Delegation
	err := s.db.One("ID", id, &v)
	if errors.Is(err, storm.ErrNotFound) {
		return nil, fberrors.ErrNotExist
	}

	return &v, err
}

func (s delegateBackend) Save(d *delegate.Delegation) error {
	return s.db.Save(d)
}

func (s delegateBackend) Delete(id uint) error {
	err := s.db.DeleteStruct(&delegate.Delegation{ID: id})
	if errors.Is(err, storm.ErrNotFound) {
		return fberrors.ErrNotExist
	}
	return err
}
