package settings

import (
	"testing"
	"time"
)

func TestRetentionDefaultsToUnlocked(t *testing.T) {
	var r Retention
	g := RetentionLock{ID: "x", UserID: 1, Path: "/q"}
	var s Settings

	if g.Active(time.Now()) != true {
		t.Fatal("a zero ExpiresAt must mean the lock lasts until released")
	}
	if inside, ancestor := s.Retention.Relation(1, "/q", false, time.Now()); inside || ancestor {
		t.Fatal("zero settings must leave every path unlocked")
	}
	if inside, ancestor := r.Relation(2, "/q", false, time.Now()); inside || ancestor {
		t.Fatal("an empty retention set must not lock anything")
	}
}

func TestRetentionLockRelation(t *testing.T) {
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	r := Retention{Locks: []RetentionLock{
		{ID: "a", UserID: 1, Path: "/quarterly"},
		{ID: "b", UserID: 2, Path: "/other"},
		{ID: "c", UserID: 1, Path: "/expired", ExpiresAt: now.Add(-time.Second)},
	}}

	cases := []struct {
		path             string
		user             uint
		fold             bool
		inside, ancestor bool
	}{
		{"/quarterly", 1, false, true, true},
		{"/quarterly/2026", 1, false, true, false},
		{"/quarterly/2026/q1.xlsx", 1, false, true, false},
		{"/Quarterly/2026", 1, false, false, false}, // case-sensitive by default
		{"/Quarterly/2026", 1, true, true, false},   // folded comparison
		{"/", 1, false, false, true},
		{"/elsewhere", 1, false, false, false},
		{"/quarterly/x", 2, false, false, false}, // other user's lock does not apply
		{"/expired/x", 1, false, false, false},   // expired lock restores ordinary rules
	}

	for _, c := range cases {
		inside, ancestor := r.Relation(c.user, c.path, c.fold, now)
		if inside != c.inside || ancestor != c.ancestor {
			t.Errorf("Relation(%d, %q) = inside:%v ancestor:%v; want %v/%v",
				c.user, c.path, inside, ancestor, c.inside, c.ancestor)
		}
	}
}

func TestRetentionExpiryIsExact(t *testing.T) {
	expires := time.Date(2026, 12, 31, 23, 59, 59, 0, time.UTC)
	r := Retention{Locks: []RetentionLock{{ID: "a", UserID: 1, Path: "/q", ExpiresAt: expires}}}

	if inside, _ := r.Relation(1, "/q", false, expires.Add(-time.Nanosecond)); !inside {
		t.Fatal("lock must still apply one nanosecond before expiry")
	}
	if inside, _ := r.Relation(1, "/q", false, expires); inside {
		t.Fatal("lock must no longer apply at the expiry instant")
	}
}

func TestRetentionCleanNormalizesAndPrunes(t *testing.T) {
	r := Retention{Locks: []RetentionLock{{Path: "\\q\\"}}}
	r.Clean()
	if r.Locks[0].Path != "/q" {
		t.Fatalf("path not normalized: %q", r.Locks[0].Path)
	}
	if r.Events == nil {
		t.Fatal("events must be non-nil")
	}

	for i := 0; i < maxRetentionEvents+10; i++ {
		r.AddEvent(RetentionEvent{Reason: string(rune('a' + i%26))})
	}
	if len(r.Events) != maxRetentionEvents {
		t.Fatalf("audit trail not bounded: %d", len(r.Events))
	}
}

func TestRetentionClock(t *testing.T) {
	frozen := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
	SetClock(func() time.Time { return frozen })
	t.Cleanup(func() { SetClock(nil) })

	if got := Now(); !got.Equal(frozen) {
		t.Fatalf("Now() = %v; want frozen %v", got, frozen)
	}

	s := &Settings{Retention: Retention{Locks: []RetentionLock{
		{ID: "a", UserID: 1, Path: "/q", ExpiresAt: frozen.Add(time.Hour)},
	}}}
	if inside, _ := s.RetentionRelation(1, "/q", false); !inside {
		t.Fatal("lock must apply while the clock is before its expiry")
	}

	frozen = frozen.Add(2 * time.Hour)
	if inside, _ := s.RetentionRelation(1, "/q", false); inside {
		t.Fatal("lock must stop applying once the frozen clock passes its expiry")
	}
}
