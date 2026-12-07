package bolt

import (
	"errors"

	"github.com/asdine/storm/v3"

	fberrors "github.com/filebrowser/filebrowser/v2/errors"
	"github.com/filebrowser/filebrowser/v2/lease"
)

type leaseBackend struct {
	db *storm.DB
}

func (l leaseBackend) All() ([]*lease.Lease, error) {
	var v []*lease.Lease
	err := l.db.All(&v)
	if errors.Is(err, storm.ErrNotFound) {
		return v, fberrors.ErrNotExist
	}

	return v, err
}

func (l leaseBackend) Get(key string) (*lease.Lease, error) {
	var v lease.Lease
	err := l.db.One("Key", key, &v)
	if errors.Is(err, storm.ErrNotFound) {
		return nil, fberrors.ErrNotExist
	}

	return &v, err
}

func (l leaseBackend) Save(v *lease.Lease) error {
	return l.db.Save(v)
}

func (l leaseBackend) Delete(key string) error {
	err := l.db.DeleteStruct(&lease.Lease{Key: key})
	if errors.Is(err, storm.ErrNotFound) {
		return nil
	}
	return err
}
