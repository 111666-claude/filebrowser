package lease_test

import (
	"errors"
	"path/filepath"
	"testing"
	"time"

	fberrors "github.com/filebrowser/filebrowser/v2/errors"
	"github.com/filebrowser/filebrowser/v2/lease"
)

// memBackend is an in-memory lease.StorageBackend for the storage-level tests.
type memBackend struct {
	leases map[string]*lease.Lease
}

func newMemBackend() *memBackend {
	return &memBackend{leases: map[string]*lease.Lease{}}
}

func (m *memBackend) All() ([]*lease.Lease, error) {
	out := make([]*lease.Lease, 0, len(m.leases))
	for _, l := range m.leases {
		out = append(out, l)
	}
	if len(out) == 0 {
		return nil, fberrors.ErrNotExist
	}
	return out, nil
}

func (m *memBackend) Get(key string) (*lease.Lease, error) {
	l, ok := m.leases[key]
	if !ok {
		return nil, fberrors.ErrNotExist
	}
	return l, nil
}

func (m *memBackend) Save(l *lease.Lease) error {
	c := *l
	m.leases[l.Key] = &c
	return nil
}

func (m *memBackend) Delete(key string) error {
	delete(m.leases, key)
	return nil
}

func frozenClock(t time.Time) func() time.Time {
	return func() time.Time { return t }
}

func newTestStorage(t *testing.T) (*lease.Storage, *memBackend, *time.Time) {
	t.Helper()
	back := newMemBackend()
	st := lease.NewStorage(back)
	now := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	clock := &now
	st.Now = func() time.Time { return *clock }
	return st, back, clock
}

func TestAcquireRenewRelease(t *testing.T) {
	st, _, clock := newTestStorage(t)

	l, err := st.Acquire("/srv/a.txt", "/a.txt", 1, "alice", "v1", time.Minute, nil)
	if err != nil {
		t.Fatalf("acquire: %v", err)
	}
	if l.HolderID != 1 || l.Version != "v1" {
		t.Fatalf("unexpected lease: %#v", l)
	}
	if l.ExpiresAt != clock.Add(time.Minute).UnixNano() {
		t.Fatalf("expiry %d not clock+1m %d", l.ExpiresAt, clock.Add(time.Minute).UnixNano())
	}

	// A second user cannot take the lease while it is live.
	if _, err := st.Acquire("/srv/a.txt", "/a.txt", 2, "bob", "v1", time.Minute, nil); !errors.Is(err, fberrors.ErrLocked) {
		t.Fatalf("expected ErrLocked for second user, got %v", err)
	}

	*clock = clock.Add(30 * time.Second)
	renewed, err := st.Renew("/srv/a.txt", 1, "v1", time.Minute)
	if err != nil {
		t.Fatalf("renew: %v", err)
	}
	if renewed.ExpiresAt != clock.Add(time.Minute).UnixNano() {
		t.Fatalf("renewed expiry not moved")
	}

	// Renewal by the wrong holder or for the wrong version is refused.
	if _, err := st.Renew("/srv/a.txt", 2, "v1", time.Minute); !errors.Is(err, fberrors.ErrLeaseHolderMismatch) {
		t.Fatalf("expected holder mismatch, got %v", err)
	}
	if _, err := st.Renew("/srv/a.txt", 1, "v2", time.Minute); !errors.Is(err, fberrors.ErrLeaseVersionMismatch) {
		t.Fatalf("expected version mismatch, got %v", err)
	}

	if err := st.Release("/srv/a.txt", 1, "v1"); err != nil {
		t.Fatalf("release: %v", err)
	}
	if _, err := st.Get("/srv/a.txt"); !errors.Is(err, fberrors.ErrNotExist) {
		t.Fatalf("expected lease to be gone, got %v", err)
	}

	// Release is likewise guarded by holder and version.
	if err := st.Release("/srv/a.txt", 1, "v1"); !errors.Is(err, fberrors.ErrNotExist) {
		t.Fatalf("expected ErrNotExist on double release, got %v", err)
	}
}

func TestLeaseExpiresWithFrozenClock(t *testing.T) {
	st, _, clock := newTestStorage(t)

	if _, err := st.Acquire("/srv/a.txt", "/a.txt", 1, "alice", "v1", time.Minute, nil); err != nil {
		t.Fatalf("acquire: %v", err)
	}

	// Still live one nanosecond before the deadline.
	*clock = clock.Add(time.Minute).Add(-time.Nanosecond)
	if _, err := st.Get("/srv/a.txt"); err != nil {
		t.Fatalf("lease should still be live: %v", err)
	}

	// Expired at the deadline: gone, and the next user may take it.
	*clock = clock.Add(time.Nanosecond)
	if _, err := st.Get("/srv/a.txt"); !errors.Is(err, fberrors.ErrNotExist) {
		t.Fatalf("expected expired lease, got %v", err)
	}

	l, err := st.Acquire("/srv/a.txt", "/a.txt", 2, "bob", "v1", time.Minute, nil)
	if err != nil {
		t.Fatalf("acquire after expiry: %v", err)
	}
	if l.HolderID != 2 {
		t.Fatalf("expected bob to hold the lease, got %#v", l)
	}
}

func TestConflictsRespectsHolderAndDescendants(t *testing.T) {
	st, _, _ := newTestStorage(t)

	if _, err := st.Acquire("/srv/dir/a.txt", "/dir/a.txt", 1, "alice", "v1", time.Minute, nil); err != nil {
		t.Fatalf("acquire: %v", err)
	}

	heldByOther := func(key string, holder uint, desc bool) bool {
		t.Helper()
		ok, err := st.Conflicts(key, holder, desc)
		if err != nil {
			t.Fatalf("conflicts: %v", err)
		}
		return ok
	}

	// The holder is never blocked by its own lease.
	if heldByOther("/srv/dir/a.txt", 1, false) {
		t.Fatal("holder must not conflict with its own lease")
	}
	// Another user is blocked on the exact file.
	if !heldByOther("/srv/dir/a.txt", 2, false) {
		t.Fatal("expected conflict on the checked-out file")
	}
	// A sibling is untouched by a lease on a child.
	if heldByOther("/srv/dir/b.txt", 2, false) {
		t.Fatal("sibling must not conflict")
	}
	// A subtree operation covering the child is blocked only when descendants
	// are considered.
	if heldByOther("/srv/dir", 2, false) {
		t.Fatal("exact match only: parent must not conflict")
	}
	if !heldByOther("/srv/dir", 2, true) {
		t.Fatal("descendant scan must find the leased child")
	}
}

func TestMoveLeasesRekeysAndRefusesCrossHolder(t *testing.T) {
	st, back, _ := newTestStorage(t)

	if _, err := st.Acquire("/srv/a.txt", "/a.txt", 1, "alice", "v1", time.Minute, nil); err != nil {
		t.Fatalf("acquire: %v", err)
	}

	moved := false
	err := st.MoveLeases("/srv/a.txt", "/srv/b.txt", 1, func() error { moved = true; return nil })
	if err != nil {
		t.Fatalf("move: %v", err)
	}
	if !moved {
		t.Fatal("move callback did not run")
	}
	if _, ok := back.leases["/srv/a.txt"]; ok {
		t.Fatal("old key still present after move")
	}
	if _, ok := back.leases["/srv/b.txt"]; !ok {
		t.Fatal("lease was not re-keyed to the destination")
	}

	// Another holder cannot move the checked-out file.
	if err := st.MoveLeases("/srv/b.txt", "/srv/c.txt", 2, func() error {
		t.Fatal("move callback must not run for a cross-holder move")
		return nil
	}); !errors.Is(err, fberrors.ErrLocked) {
		t.Fatalf("expected ErrLocked, got %v", err)
	}

	// The holder can; and a move into a directory containing a lease on someone
	// else's file is refused.
	err = st.MoveLeases("/srv/b.txt", "/srv/dir/b.txt", 1, func() error { return nil })
	if err != nil {
		t.Fatalf("move into dir: %v", err)
	}
	if _, err := st.Acquire("/srv/dir/c.txt", "/dir/c.txt", 2, "bob", "v1", time.Minute, nil); err != nil {
		t.Fatalf("acquire bob: %v", err)
	}
	err = st.MoveLeases("/srv/dir", "/srv/elsewhere", 1, func() error { return nil })
	if !errors.Is(err, fberrors.ErrLocked) {
		t.Fatalf("expected ErrLocked moving a dir with another user's lease, got %v", err)
	}

	// Moving an unleased directory on top of a directory that holds another
	// user's leased file must also be refused: the move would replace it.
	if _, err := st.Acquire("/srv/victim/x.txt", "/victim/x.txt", 2, "bob", "v1", time.Minute, nil); err != nil {
		t.Fatalf("acquire victim: %v", err)
	}
	err = st.MoveLeases("/srv/spare", "/srv/victim", 1, func() error { return nil })
	if !errors.Is(err, fberrors.ErrLocked) {
		t.Fatalf("expected ErrLocked moving over a leased directory, got %v", err)
	}
}

func TestMoveLeasesDirRebaseAndForgetKeyUsesSeparator(t *testing.T) {
	st, back, _ := newTestStorage(t)

	if _, err := st.Acquire(filepath.Join("/srv", "dir", "a.txt"), "/dir/a.txt", 1, "alice", "v1", time.Minute, nil); err != nil {
		t.Fatalf("acquire: %v", err)
	}

	if err := st.MoveLeases("/srv/dir", "/srv/newdir", 1, func() error { return nil }); err != nil {
		t.Fatalf("move dir: %v", err)
	}
	want := filepath.Join("/srv", "newdir", "a.txt")
	if _, ok := back.leases[want]; !ok {
		t.Fatalf("lease not rebased under destination; have %v", keys(back))
	}

	// A prefix that merely shares the string must not be forgotten: /srv/newdir
	// must not match /srv/newdir2.
	if _, err := st.Acquire("/srv/newdir2/a.txt", "/newdir2/a.txt", 1, "alice", "v1", time.Minute, nil); err != nil {
		t.Fatalf("acquire sibling: %v", err)
	}
	st.Forget("/srv/newdir")
	if _, ok := back.leases["/srv/newdir2/a.txt"]; !ok {
		t.Fatal("Forget must not drop a lease on a sibling with a shared prefix")
	}
	if _, ok := back.leases[want]; ok {
		t.Fatal("Forget must drop the lease under the deleted path")
	}
}

func keys(b *memBackend) []string {
	out := make([]string, 0, len(b.leases))
	for k := range b.leases {
		out = append(out, k)
	}
	return out
}
