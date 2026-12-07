package bolt

import (
	"errors"

	"github.com/asdine/storm/v3"
	"github.com/asdine/storm/v3/q"

	"github.com/filebrowser/filebrowser/v2/archivetask"
)

// archiveTaskBackend persists archivetask.Task records in the shared Storm
// database. Storm keeps each struct type in its own bucket, so no migration
// is needed.
type archiveTaskBackend struct {
	db *storm.DB
}

// NewArchiveTaskStore returns an archivetask.Store backed by db.
func NewArchiveTaskStore(db *storm.DB) archivetask.Store {
	return &archiveTaskBackend{db: db}
}

func (b *archiveTaskBackend) SaveTask(t *archivetask.Task) error {
	return b.db.Save(t)
}

func (b *archiveTaskBackend) GetTask(id string) (*archivetask.Task, error) {
	var t archivetask.Task
	err := b.db.One("ID", id, &t)
	if errors.Is(err, storm.ErrNotFound) {
		return nil, archivetask.ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	return &t, nil
}

func (b *archiveTaskBackend) ListTasksByUser(userID uint) ([]*archivetask.Task, error) {
	var tasks []*archivetask.Task
	err := b.db.Select(q.Eq("UserID", userID)).OrderBy("CreatedAt").Reverse().Find(&tasks)
	if errors.Is(err, storm.ErrNotFound) {
		return []*archivetask.Task{}, nil
	}
	if err != nil {
		return nil, err
	}
	return tasks, nil
}

func (b *archiveTaskBackend) ListAllTasks() ([]*archivetask.Task, error) {
	var tasks []*archivetask.Task
	err := b.db.All(&tasks)
	if errors.Is(err, storm.ErrNotFound) {
		return []*archivetask.Task{}, nil
	}
	if err != nil {
		return nil, err
	}
	return tasks, nil
}

func (b *archiveTaskBackend) DeleteTask(id string) error {
	err := b.db.DeleteStruct(&archivetask.Task{ID: id})
	if errors.Is(err, storm.ErrNotFound) {
		return nil
	}
	return err
}

func (b *archiveTaskBackend) FindDedupTask(userID uint, key string) (*archivetask.Task, error) {
	var tasks []*archivetask.Task
	err := b.db.Select(q.Eq("UserID", userID), q.Eq("DedupKey", key)).
		OrderBy("CreatedAt").Reverse().Find(&tasks)
	if errors.Is(err, storm.ErrNotFound) || len(tasks) == 0 {
		return nil, archivetask.ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	return tasks[0], nil
}
