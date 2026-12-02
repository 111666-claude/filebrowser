package share

import (
	"errors"
	"sync"
	"testing"

	fberrors "github.com/filebrowser/filebrowser/v2/errors"
)

// memBackend is a minimal in-memory share backend used to exercise the
// claim/commit/release bookkeeping without touching a real database.
type memBackend struct {
	mu    sync.Mutex
	links map[string]*Link
}

func newMemBackend(links ...*Link) *memBackend {
	b := &memBackend{links: make(map[string]*Link, len(links))}
	for _, l := range links {
		cp := *l
		b.links[l.Hash] = &cp
	}
	return b
}

func (b *memBackend) All() ([]*Link, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	links := make([]*Link, 0, len(b.links))
	for _, l := range b.links {
		cp := *l
		links = append(links, &cp)
	}
	return links, nil
}

func (b *memBackend) FindByUserID(id uint) ([]*Link, error) {
	links, _ := b.All()
	out := links[:0]
	for _, l := range links {
		if l.UserID == id {
			out = append(out, l)
		}
	}
	return out, nil
}

func (b *memBackend) GetByHash(hash string) (*Link, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	l, ok := b.links[hash]
	if !ok {
		return nil, fberrors.ErrNotExist
	}
	cp := *l
	return &cp, nil
}

func (b *memBackend) GetPermanent(path string, id uint) (*Link, error) {
	return nil, fberrors.ErrNotExist
}

func (b *memBackend) Gets(path string, id uint) ([]*Link, error) {
	return nil, fberrors.ErrNotExist
}

func (b *memBackend) Save(l *Link) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	cp := *l
	b.links[l.Hash] = &cp
	return nil
}

func (b *memBackend) Delete(hash string) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	delete(b.links, hash)
	return nil
}

func (b *memBackend) DeleteWithPathPrefix(string, uint) error { return nil }

func TestClaimDownloadConcurrentSingleSlot(t *testing.T) {
	t.Parallel()

	back := newMemBackend(&Link{Hash: "h", UserID: 1, MaxDownloads: 1})
	store := NewStorage(back)

	const workers = 64
	results := make(chan error, workers)
	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := store.ClaimDownload("h")
			results <- err
		}()
	}
	wg.Wait()
	close(results)

	var granted int
	for err := range results {
		switch {
		case err == nil:
			granted++
		case errors.Is(err, fberrors.ErrDownloadLimitReached):
			// expected for the losers
		default:
			t.Fatalf("unexpected claim error: %v", err)
		}
	}

	if granted != 1 {
		t.Fatalf("granted %d claims on a one-slot share, want 1", granted)
	}
}

func TestReleaseDownloadReturnsSlot(t *testing.T) {
	t.Parallel()

	back := newMemBackend(&Link{Hash: "h", UserID: 1, MaxDownloads: 1})
	store := NewStorage(back)

	if _, err := store.ClaimDownload("h"); err != nil {
		t.Fatalf("first claim failed: %v", err)
	}
	if _, err := store.ClaimDownload("h"); !errors.Is(err, fberrors.ErrDownloadLimitReached) {
		t.Fatalf("second claim expected limit error, got %v", err)
	}

	store.ReleaseDownload("h")

	if _, err := store.ClaimDownload("h"); err != nil {
		t.Fatalf("claim after release failed: %v", err)
	}
}

func TestCommitDownloadPersistsCount(t *testing.T) {
	t.Parallel()

	back := newMemBackend(&Link{Hash: "h", UserID: 1, MaxDownloads: 1})
	store := NewStorage(back)

	link, err := store.ClaimDownload("h")
	if err != nil {
		t.Fatalf("claim failed: %v", err)
	}
	if err := store.CommitDownload(link.Hash); err != nil {
		t.Fatalf("commit failed: %v", err)
	}

	// The successful count is persisted on the backend, so a fresh Storage
	// (standing in for a restarted process) still sees the slot consumed.
	reopened := NewStorage(back)
	persisted, err := reopened.GetByHash("h")
	if err != nil {
		t.Fatalf("get after reopen failed: %v", err)
	}
	if persisted.Downloads != 1 {
		t.Fatalf("persisted Downloads = %d, want 1", persisted.Downloads)
	}

	if _, err := reopened.ClaimDownload("h"); !errors.Is(err, fberrors.ErrDownloadLimitReached) {
		t.Fatalf("claim after restart expected limit error, got %v", err)
	}
}

func TestClaimDownloadExpiredLink(t *testing.T) {
	t.Parallel()

	// Expire in the past (unix seconds); GetByHash treats it as deleted.
	back := newMemBackend(&Link{Hash: "h", UserID: 1, Expire: 1, MaxDownloads: 1})
	store := NewStorage(back)

	if _, err := store.ClaimDownload("h"); !errors.Is(err, fberrors.ErrNotExist) {
		t.Fatalf("expired share claim expected ErrNotExist, got %v", err)
	}
}

func TestClaimDownloadUnlimited(t *testing.T) {
	t.Parallel()

	back := newMemBackend(&Link{Hash: "h", UserID: 1})
	store := NewStorage(back)

	for i := 0; i < 10; i++ {
		if _, err := store.ClaimDownload("h"); err != nil {
			t.Fatalf("claim %d on unlimited share failed: %v", i, err)
		}
	}
	if got := store.InFlight("h"); got != 10 {
		t.Fatalf("InFlight = %d, want 10", got)
	}
}
