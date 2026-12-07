package audit

import (
	"sync"
	"testing"
	"time"
)

func TestStoreRingBoundedEvictionAndSequence(t *testing.T) {
	s := NewStore(3)
	if s.Capacity() != 3 {
		t.Fatalf("capacity = %d, want 3", s.Capacity())
	}

	for i := 0; i < 5; i++ {
		s.Record(&Entry{Username: "u", Action: ActionDelete, Path: "/x"})
	}

	if s.Len() != 3 {
		t.Fatalf("len = %d, want bounded ring size 3", s.Len())
	}

	entries, total := s.Query(Filter{Limit: 100})
	if total != 3 || len(entries) != 3 {
		t.Fatalf("query total=%d len=%d, want 3/3", total, len(entries))
	}

	// IDs 3,4,5 survive; the oldest two (IDs 1,2) were evicted.
	if entries[0].ID != 3 || entries[1].ID != 4 || entries[2].ID != 5 {
		t.Fatalf("unexpected surviving ids: %d,%d,%d", entries[0].ID, entries[1].ID, entries[2].ID)
	}
}

func TestStoreRecordAssignsIDTimeAndResult(t *testing.T) {
	s := NewStore(0) // default capacity
	e := s.Record(&Entry{UserID: 7, Username: "alice", Action: ActionMove, Path: "/a"})
	if e.ID != 1 {
		t.Fatalf("id = %d, want 1", e.ID)
	}
	if e.Time.IsZero() {
		t.Fatal("time should be assigned")
	}
	if e.Result != ResultSuccess {
		t.Fatalf("result = %q, want %q", e.Result, ResultSuccess)
	}
	if s.Capacity() != DefaultCapacity {
		t.Fatalf("default capacity = %d, want %d", s.Capacity(), DefaultCapacity)
	}
}

func TestStoreQueryFiltersOrderAndPaging(t *testing.T) {
	base := time.Date(2026, 12, 7, 10, 0, 0, 0, time.UTC)
	s := NewStore(100)

	mk := func(id uint64, user uint, name string, action Action, path string, at time.Time) *Entry {
		return &Entry{
			ID: id, Time: at, UserID: user, Username: name,
			Action: action, Path: path, RequestID: "r",
		}
	}

	s.Record(mk(1, 1, "alice", ActionMove, "/a", base))
	s.Record(mk(2, 2, "bob", ActionDelete, "/b", base.Add(time.Minute)))
	s.Record(mk(3, 1, "alice", ActionShareRevoke, "/c", base.Add(2*time.Minute)))
	s.Record(mk(4, 2, "bob", ActionMove, "/d", base.Add(3*time.Minute)))
	s.Record(mk(5, 1, "alice", ActionDelete, "/a", base.Add(4*time.Minute)))

	t.Run("all ascending insertion order", func(t *testing.T) {
		got, total := s.Query(Filter{Limit: 10})
		if total != 5 || len(got) != 5 {
			t.Fatalf("total=%d len=%d", total, len(got))
		}
		for i, e := range got {
			if e.ID != uint64(i+1) {
				t.Fatalf("asc order broken at %d: id=%d", i, e.ID)
			}
		}
	})

	t.Run("desc newest first", func(t *testing.T) {
		got, _ := s.Query(Filter{Limit: 10, Desc: true})
		if got[0].ID != 5 || got[4].ID != 1 {
			t.Fatalf("desc order wrong: first=%d last=%d", got[0].ID, got[len(got)-1].ID)
		}
	})

	t.Run("filter by user", func(t *testing.T) {
		got, total := s.Query(Filter{UserID: 1, Limit: 10})
		if total != 3 || len(got) != 3 {
			t.Fatalf("alice: total=%d len=%d", total, len(got))
		}
		for _, e := range got {
			if e.UserID != 1 {
				t.Fatalf("entry %d has user %d", e.ID, e.UserID)
			}
		}
	})

	t.Run("filter by username and action", func(t *testing.T) {
		got, total := s.Query(Filter{Username: "bob", Action: ActionMove, Limit: 10})
		if total != 1 || len(got) != 1 || got[0].ID != 4 {
			t.Fatalf("bob+move: total=%d entries=%+v", total, got)
		}
	})

	t.Run("filter by time window inclusive", func(t *testing.T) {
		start := base.Add(50 * time.Second)
		end := base.Add(3 * time.Minute)
		got, total := s.Query(Filter{Start: start, End: end, Limit: 10})
		// entries at +1m (id2), +2m (id3), +3m (id4); id1 at base is excluded
		if total != 3 {
			t.Fatalf("time window total = %d, want 3 (%+v)", total, got)
		}
		if got[0].ID != 2 || got[2].ID != 4 {
			t.Fatalf("unexpected window entries: %+v", got)
		}

		// An upper bound exactly at id3's timestamp includes id3.
		_, total = s.Query(Filter{End: base.Add(2 * time.Minute), Limit: 10})
		if total != 3 { // id1, id2, id3
			t.Fatalf("inclusive end total = %d, want 3", total)
		}
	})

	t.Run("pagination bounds", func(t *testing.T) {
		got, total := s.Query(Filter{Limit: 2, Offset: 1})
		if total != 5 || len(got) != 2 || got[0].ID != 2 || got[1].ID != 3 {
			t.Fatalf("page = %+v total=%d", got, total)
		}
		got, _ = s.Query(Filter{Limit: 10, Offset: 100})
		if len(got) != 0 {
			t.Fatalf("out-of-range offset returned %d entries", len(got))
		}
	})

	t.Run("limit clamped to max", func(t *testing.T) {
		got, _ := s.Query(Filter{Limit: 1_000_000})
		if len(got) != 5 {
			t.Fatalf("clamped page returned %d", len(got))
		}
		if NormalizeLimit(0) != DefaultLimit || NormalizeLimit(99999) != MaxLimit {
			t.Fatal("limit normalization wrong")
		}
	})
}

func TestNormalizePath(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		{"", "/"},
		{"/", "/"},
		{"a/b", "/a/b"},
		{"/a/b/", "/a/b"},
		{"//a//b", "/a/b"},
		{"/a/../b", "/b"},
		{"/a/./b", "/a/b"},
		{"a/../../etc", "/etc"},
		{"  /spaced/path ", "/spaced/path"},
	}
	for _, tc := range cases {
		if got := NormalizePath(tc.in); got != tc.want {
			t.Errorf("NormalizePath(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestParseActionAliases(t *testing.T) {
	cases := map[string]Action{
		"":             "",
		"move":         ActionMove,
		"rename":       ActionMove,
		"DELETE":       ActionDelete,
		"remove":       ActionDelete,
		"share_revoke": ActionShareRevoke,
		"share-delete": ActionShareRevoke,
		"revoke":       ActionShareRevoke,
		"unshare":      ActionShareRevoke,
		"totally-new":  Action("totally-new"),
	}
	for in, want := range cases {
		if got := ParseAction(in); got != want {
			t.Errorf("ParseAction(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestStoreConcurrentRecordAndQuery(t *testing.T) {
	s := NewStore(500)
	const goroutines = 16
	const perGoroutine = 100

	var wg sync.WaitGroup
	actions := []Action{ActionMove, ActionDelete, ActionShareRevoke}
	for g := 0; g < goroutines; g++ {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			for i := 0; i < perGoroutine; i++ {
				s.Record(&Entry{
					Username: "u", UserID: uint(g % 4),
					Action: actions[g%len(actions)], Path: "/p", RequestID: "r",
				})
				_, _ = s.Query(Filter{Limit: 50})
			}
		}(g)
	}
	wg.Wait()

	// Capacity 500 bounds the ring even though 1600 records were written.
	if s.Len() != 500 {
		t.Fatalf("len = %d, want bounded 500", s.Len())
	}
	entries, total := s.Query(Filter{Limit: 1000})
	if total != 500 || len(entries) != 500 {
		t.Fatalf("query total=%d len=%d, want 500/500", total, len(entries))
	}
	// IDs are unique across concurrent writers.
	seen := make(map[uint64]struct{}, len(entries))
	for _, e := range entries {
		if _, dup := seen[e.ID]; dup {
			t.Fatalf("duplicate entry id %d", e.ID)
		}
		seen[e.ID] = struct{}{}
	}
}
