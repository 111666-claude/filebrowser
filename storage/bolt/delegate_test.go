package bolt

import (
	"os"
	"testing"

	"github.com/asdine/storm/v3"

	"github.com/filebrowser/filebrowser/v2/delegate"
	fberrors "github.com/filebrowser/filebrowser/v2/errors"
)

func newTestDelegateBackend(t *testing.T) delegateBackend {
	t.Helper()

	f, err := os.CreateTemp(t.TempDir(), "delegations-*.db")
	if err != nil {
		t.Fatalf("failed to create temp db: %v", err)
	}
	_ = f.Close()

	db, err := storm.Open(f.Name())
	if err != nil {
		t.Fatalf("failed to open db: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })

	return delegateBackend{db: db}
}

func TestDelegateBackendRoundTrip(t *testing.T) {
	t.Parallel()

	s := newTestDelegateBackend(t)

	// Empty store reports not-exist rather than a storm error.
	if _, err := s.FindByUserID(2); err != fberrors.ErrNotExist {
		t.Fatalf("expected ErrNotExist on empty store, got %v", err)
	}

	grants := []*delegate.Delegation{
		{OwnerID: 1, UserID: 2, Path: "/alpha"},
		{OwnerID: 1, UserID: 3, Path: "/alpha"},
		{OwnerID: 3, UserID: 2, Path: "/beta"},
	}
	for _, g := range grants {
		if err := s.Save(g); err != nil {
			t.Fatalf("Save returned error: %v", err)
		}
		if g.ID == 0 {
			t.Fatalf("Save did not assign an ID: %+v", g)
		}
	}

	received, err := s.FindByUserID(2)
	if err != nil {
		t.Fatalf("FindByUserID returned error: %v", err)
	}
	if len(received) != 2 {
		t.Fatalf("FindByUserID(2) returned %d delegations, want 2", len(received))
	}

	owned, err := s.FindByOwnerID(1)
	if err != nil {
		t.Fatalf("FindByOwnerID returned error: %v", err)
	}
	if len(owned) != 2 {
		t.Fatalf("FindByOwnerID(1) returned %d delegations, want 2", len(owned))
	}

	got, err := s.Get(grants[0].ID)
	if err != nil {
		t.Fatalf("Get returned error: %v", err)
	}
	if got.Path != "/alpha" || got.OwnerID != 1 || got.UserID != 2 {
		t.Fatalf("Get returned %+v", got)
	}

	// Revocation removes the row immediately.
	if err := s.Delete(grants[0].ID); err != nil {
		t.Fatalf("Delete returned error: %v", err)
	}
	if _, err := s.Get(grants[0].ID); err != fberrors.ErrNotExist {
		t.Fatalf("expected ErrNotExist after Delete, got %v", err)
	}
	remaining, err := s.FindByUserID(2)
	if err != nil {
		t.Fatalf("FindByUserID(2) after Delete returned error: %v", err)
	}
	if len(remaining) != 1 || remaining[0].Path != "/beta" {
		t.Fatalf("FindByUserID(2) after Delete returned %+v", remaining)
	}
}
