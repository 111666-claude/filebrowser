package rulepolicy

import (
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/filebrowser/filebrowser/v2/rules"
	"github.com/filebrowser/filebrowser/v2/settings"
	"github.com/filebrowser/filebrowser/v2/users"
)

func TestDecisionLastMatchWinsAndNestedPrecedence(t *testing.T) {
	global := []rules.Rule{
		{Path: "/projects", Allow: true},
		{Path: "/projects/secret", Allow: false},
		{Path: "/projects/secret/marker.txt", Allow: true},
	}

	cases := []struct {
		path  string
		allow bool
		scope string
		index int
	}{
		{"/", true, "", -1}, // no match -> default allow, no trace
		{"/projects", true, "global", 0},
		{"/projects/public.txt", true, "global", 0},
		{"/projects/secret", false, "global", 1},
		{"/projects/secret/inner/deep.txt", false, "global", 1},
		{"/projects/secret/marker.txt", true, "global", 2},
	}
	for _, tc := range cases {
		got, match := Decision(global, nil, tc.path, false)
		if got != tc.allow {
			t.Errorf("Decision(%q) allow=%v; want %v", tc.path, got, tc.allow)
		}
		if tc.scope == "" {
			if match != nil {
				t.Errorf("Decision(%q) match=%+v; want nil (no rule matched)", tc.path, match)
			}
			continue
		}
		if match == nil || match.Scope != tc.scope || match.Index != tc.index {
			t.Errorf("Decision(%q) match=%+v; want scope=%s index=%d", tc.path, match, tc.scope, tc.index)
		}
	}

	// User rules are evaluated after global rules and can override them.
	userRules := []rules.Rule{{Path: "/projects/secret/marker.txt", Allow: false}}
	got, match := Decision(global, userRules, "/projects/secret/marker.txt", false)
	if got != false || match == nil || match.Scope != "user" || match.Index != 0 {
		t.Errorf("user override: got allow=%v match=%+v; want false/user/0", got, match)
	}
}

func TestCapabilitiesGateByPermissionBits(t *testing.T) {
	global := []rules.Rule{{Path: "/", Allow: true}}
	full := Subject{ID: 1, Username: "full", Perm: users.Permissions{Create: true, Modify: true, Download: true}}
	downloadOnly := Subject{ID: 2, Username: "ro", Perm: users.Permissions{Download: true}}
	noPerms := Subject{ID: 3, Username: "none"}

	report, err := BuildReport(global, global, []Subject{full, downloadOnly, noPerms}, []string{"/a.txt"}, false, full, []string{"/"})
	if err != nil {
		t.Fatal(err)
	}
	byUser := map[uint]Row{}
	for _, row := range report.Rows {
		byUser[row.UserID] = row
	}
	if c := byUser[1].New; !c.Read || !c.Modify || !c.Download {
		t.Errorf("full caps=%+v; want all true", c)
	}
	if c := byUser[2].New; !c.Read || c.Modify || !c.Download {
		t.Errorf("download-only caps=%+v; want read+download, no modify", c)
	}
	if c := byUser[3].New; !c.Read || c.Modify || c.Download {
		t.Errorf("no-perms caps=%+v; want read only (authentication implies read)", c)
	}
}

func TestSelfLockOnlyFlagsRegressionsForAdmin(t *testing.T) {
	admin := Subject{ID: 1, Username: "admin", Perm: users.Permissions{Admin: true, Modify: true}}
	old := []rules.Rule{{Path: "/projects", Allow: true}}
	new := []rules.Rule{
		{Path: "/", Allow: true},
		{Path: "/projects", Allow: true},
		{Path: "/manage", Allow: false},
	}
	rep := CheckSelfLock(old, new, admin, []string{"/", "/manage", "/projects"}, false)
	if !rep.Blocking {
		t.Fatalf("expected blocking self-lock report, got %+v", rep)
	}
	if len(rep.BlockedPaths) != 1 || rep.BlockedPaths[0] != "/manage" {
		t.Errorf("blocked paths=%v; want [/manage]", rep.BlockedPaths)
	}

	// An admin personal allow rule evaluated after the global deny lifts the
	// lock: the combined decision for /manage is allow.
	adminWithException := admin
	adminWithException.Rules = []rules.Rule{{Path: "/manage", Allow: true}}
	rep2 := CheckSelfLock(old, new, adminWithException, []string{"/manage"}, false)
	if rep2.Blocking {
		t.Errorf("personal allow exception should prevent self-lock: %+v", rep2.BlockedPaths)
	}

	// A candidate that merely keeps the status quo is never blocking.
	rep3 := CheckSelfLock(old, old, admin, []string{"/", "/projects"}, false)
	if rep3.Blocking {
		t.Errorf("unchanged rules must not be a self-lock: %+v", rep3.BlockedPaths)
	}
}

// fakeSettingsStore is an in-memory SettingsStore for Publisher tests.
type fakeSettingsStore struct {
	mu       sync.Mutex
	settings *settings.Settings
	saveErr  error
}

func (s *fakeSettingsStore) Get() (*settings.Settings, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	cp := *s.settings
	return &cp, nil
}

func (s *fakeSettingsStore) Save(set *settings.Settings) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.saveErr != nil {
		return s.saveErr
	}
	cp := *set
	s.settings = &cp
	return nil
}

func TestPublisherVersionCASAndExpiry(t *testing.T) {
	clock := &fakeClock{t: time.Unix(1_700_000_000, 0)}
	drafts := NewDraftStore(WithClock(clock.now))
	store := &fakeSettingsStore{settings: &settings.Settings{Key: []byte("k"), RulesVersion: 1}}
	pub := NewPublisher(store, drafts)

	candidate := []rules.Rule{{Path: "/secret", Allow: false}}
	d := drafts.Create(&Draft{BaseVersion: 1, Rules: candidate, TTLSeconds: 60})

	// A stale base version is rejected without saving.
	stale := drafts.Create(&Draft{BaseVersion: 0, Rules: candidate, TTLSeconds: 60})
	_, err := pub.Publish(PublishInput{DraftID: stale.ID, Admin: Subject{ID: 1}, Probes: []string{"/"}})
	var conflict *VersionConflictError
	if !errors.As(err, &conflict) || conflict.Current != 1 || conflict.Expected != 0 {
		t.Fatalf("stale publish err=%v; want VersionConflictError{0,1}", err)
	}
	got, _ := store.Get()
	if got.RulesVersion != 1 {
		t.Fatalf("rejected publish advanced version to %d", got.RulesVersion)
	}

	// Expiry is enforced.
	clock.advance(90 * time.Second)
	_, err = pub.Publish(PublishInput{DraftID: d.ID, Admin: Subject{ID: 1}, Probes: []string{"/"}})
	if !errors.Is(err, ErrDraftExpired) {
		t.Fatalf("expired publish err=%v; want ErrDraftExpired", err)
	}

	// A fresh draft at version 1 publishes as version 2 and consumes the draft.
	d2 := drafts.Create(&Draft{BaseVersion: 1, Rules: candidate, TTLSeconds: 60})
	res, err := pub.Publish(PublishInput{DraftID: d2.ID, Admin: Subject{ID: 1}, Probes: []string{"/"}})
	if err != nil {
		t.Fatalf("publish: %v", err)
	}
	if res.Version != 2 || res.PreviousVersion != 1 {
		t.Errorf("result version=%d prev=%d; want 2/1", res.Version, res.PreviousVersion)
	}
	if _, err := drafts.Get(d2.ID); !errors.Is(err, ErrDraftNotFound) {
		t.Errorf("published draft should be consumed; Get err=%v", err)
	}
	got, _ = store.Get()
	if got.RulesVersion != 2 || len(got.Rules) != 1 || got.Rules[0].Path != "/secret" {
		t.Errorf("committed settings = version %d rules %+v", got.RulesVersion, got.Rules)
	}
}

func TestPublisherSelfLockRejectsAtomically(t *testing.T) {
	drafts := NewDraftStore()
	store := &fakeSettingsStore{settings: &settings.Settings{Key: []byte("k"), RulesVersion: 2}}
	pub := NewPublisher(store, drafts)

	// Candidate denies the admin's root probe.
	d := drafts.Create(&Draft{
		BaseVersion: 2,
		Rules:       []rules.Rule{{Path: "/", Allow: false}},
		TTLSeconds:  60,
	})
	_, err := pub.Publish(PublishInput{
		DraftID: d.ID,
		Admin:   Subject{ID: 1, Username: "admin"},
		Probes:  []string{"/"},
	})
	var lockErr *SelfLockError
	if !errors.As(err, &lockErr) || !lockErr.Report.Blocking {
		t.Fatalf("err=%v; want SelfLockError", err)
	}
	got, _ := store.Get()
	if got.RulesVersion != 2 || len(got.Rules) != 0 {
		t.Fatalf("self-lock rejection must not write settings: version=%d rules=%+v", got.RulesVersion, got.Rules)
	}
	// The draft is still usable after a rejection (the admin can adjust and
	// retry with the same ticket's analysis... in practice they regenerate; the
	// key guarantee is no commit and no consumption).
	if _, err := drafts.Get(d.ID); err != nil {
		t.Errorf("rejected draft should remain available: %v", err)
	}
}

type fakeClock struct{ t time.Time }

func (c *fakeClock) now() time.Time          { return c.t }
func (c *fakeClock) advance(d time.Duration) { c.t = c.t.Add(d) }
