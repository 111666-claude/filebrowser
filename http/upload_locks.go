package fbhttp

import (
	"sync"
	"sync/atomic"
)

// uploadKeyLock is the exclusive transition lock for a single upload key
// (the upload file's real path). One PATCH at a time may run the
// offset-check -> write -> sync -> completion transition for that key.
type uploadKeyLock struct {
	mu sync.Mutex

	// refs counts handed-out Lock calls that have not been released yet;
	// the registry uses it to decide when the map entry can be removed.
	refs int

	// waiting is the number of goroutines currently blocked acquiring mu.
	// It is only used by tests to wait until concurrent requests are queued
	// on the same upload before releasing a controlled write gate.
	waiting atomic.Int32
}

func (l *uploadKeyLock) acquire() {
	l.waiting.Add(1)
	l.mu.Lock()
	l.waiting.Add(-1)
}

// uploadLockRegistry hands out one exclusive lock per upload key. Locks for
// different keys are independent, so concurrent uploads keep running in
// parallel; only requests touching the same upload are serialized.
//
// Entries are reference-counted and removed once every handed-out lock has
// been released, so a long-running server does not accumulate one mutex per
// upload ever created.
type uploadLockRegistry struct {
	mu    sync.Mutex
	locks map[string]*uploadKeyLock
}

func newUploadLockRegistry() *uploadLockRegistry {
	return &uploadLockRegistry{locks: make(map[string]*uploadKeyLock)}
}

// Lock acquires the exclusive lock for key and returns a release function.
// The release is idempotent and must be called when the transition is done.
func (r *uploadLockRegistry) Lock(key string) func() {
	r.mu.Lock()
	l := r.locks[key]
	if l == nil {
		l = &uploadKeyLock{}
		r.locks[key] = l
	}
	l.refs++
	r.mu.Unlock()

	l.acquire()

	var once sync.Once
	return func() {
		once.Do(func() {
			l.mu.Unlock()

			r.mu.Lock()
			l.refs--
			if l.refs == 0 {
				delete(r.locks, key)
			}
			r.mu.Unlock()
		})
	}
}

// waitingForKey reports how many callers are blocked waiting for key's lock.
// It exists for deterministic concurrency tests.
func (r *uploadLockRegistry) waitingForKey(key string) int {
	r.mu.Lock()
	l := r.locks[key]
	r.mu.Unlock()
	if l == nil {
		return 0
	}
	return int(l.waiting.Load())
}

// waitingTotal reports the number of callers blocked on any key's lock. It
// exists for deterministic concurrency tests that own a fresh registry.
func (r *uploadLockRegistry) waitingTotal() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	total := 0
	for _, l := range r.locks {
		total += int(l.waiting.Load())
	}
	return total
}
