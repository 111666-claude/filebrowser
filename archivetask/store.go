package archivetask

import (
	"sort"
	"sync"
)

// Store persists archive tasks. The bolt-backed implementation lives in
// storage/bolt; MemoryStore is used by unit tests.
type Store interface {
	// SaveTask inserts or updates a task.
	SaveTask(t *Task) error
	// GetTask returns a task by ID or ErrNotFound.
	GetTask(id string) (*Task, error)
	// ListTasksByUser returns all tasks owned by userID, newest first.
	ListTasksByUser(userID uint) ([]*Task, error)
	// ListAllTasks returns every task (used by restart recovery and sweep).
	ListAllTasks() ([]*Task, error)
	// DeleteTask removes a task record. It is idempotent for a missing task.
	DeleteTask(id string) error
	// FindDedupTask returns the most recent task with the given dedup key for
	// the user, or ErrNotFound when none exists.
	FindDedupTask(userID uint, key string) (*Task, error)
}

// MemoryStore is a concurrency-safe in-memory Store. It stores deep copies so
// callers mutating a returned task cannot alias stored state.
type MemoryStore struct {
	mu    sync.RWMutex
	tasks map[string]*Task
}

// NewMemoryStore creates an empty MemoryStore.
func NewMemoryStore() *MemoryStore {
	return &MemoryStore{tasks: make(map[string]*Task)}
}

func cloneTask(t *Task) *Task {
	if t == nil {
		return nil
	}
	cp := *t
	if t.Entries != nil {
		cp.Entries = append([]Entry(nil), t.Entries...)
	}
	return &cp
}

// snapshotTask returns a shallow copy of t. The Entries manifest is frozen at
// creation and never mutated afterwards, so sharing its backing array across
// progress snapshots is safe; this avoids copying a potentially huge manifest
// on every progress update or status poll.
func snapshotTask(t *Task) *Task {
	if t == nil {
		return nil
	}
	cp := *t
	return &cp
}

// SaveTask implements Store.
func (s *MemoryStore) SaveTask(t *Task) error {
	if t == nil || t.ID == "" {
		return ErrNotFound
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.tasks[t.ID] = cloneTask(t)
	return nil
}

// GetTask implements Store.
func (s *MemoryStore) GetTask(id string) (*Task, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	t, ok := s.tasks[id]
	if !ok {
		return nil, ErrNotFound
	}
	return cloneTask(t), nil
}

// ListTasksByUser implements Store.
func (s *MemoryStore) ListTasksByUser(userID uint) ([]*Task, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	var out []*Task
	for _, t := range s.tasks {
		if t.UserID == userID {
			out = append(out, cloneTask(t))
		}
	}
	sortTasksNewestFirst(out)
	return out, nil
}

// ListAllTasks implements Store.
func (s *MemoryStore) ListAllTasks() ([]*Task, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]*Task, 0, len(s.tasks))
	for _, t := range s.tasks {
		out = append(out, cloneTask(t))
	}
	sortTasksNewestFirst(out)
	return out, nil
}

// DeleteTask implements Store.
func (s *MemoryStore) DeleteTask(id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.tasks, id)
	return nil
}

// FindDedupTask implements Store.
func (s *MemoryStore) FindDedupTask(userID uint, key string) (*Task, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	var best *Task
	for _, t := range s.tasks {
		if t.UserID == userID && t.DedupKey == key {
			if best == nil || t.CreatedAt.After(best.CreatedAt) ||
				(t.CreatedAt.Equal(best.CreatedAt) && t.ID > best.ID) {
				best = t
			}
		}
	}
	if best == nil {
		return nil, ErrNotFound
	}
	return cloneTask(best), nil
}

func sortTasksNewestFirst(tasks []*Task) {
	sort.SliceStable(tasks, func(i, j int) bool {
		if tasks[i].CreatedAt.Equal(tasks[j].CreatedAt) {
			return tasks[i].ID > tasks[j].ID
		}
		return tasks[i].CreatedAt.After(tasks[j].CreatedAt)
	})
}
