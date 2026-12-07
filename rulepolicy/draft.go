package rulepolicy

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/filebrowser/filebrowser/v2/rules"
	"github.com/filebrowser/filebrowser/v2/settings"
)

const (
	// DefaultDraftTTL is how long a preview ticket stays publishable.
	DefaultDraftTTL = 10 * time.Minute
	// MaxDraftTTL bounds the client-requested TTL.
	MaxDraftTTL = time.Hour
	// MinDraftTTL keeps a positive lifetime even for aggressive callers.
	MinDraftTTL = time.Second
)

// Sentinel errors for the draft/publish flow. HTTP handlers map them to status
// codes; tests can assert on them directly.
var (
	// ErrDraftNotFound means the preview id is unknown (or was consumed).
	ErrDraftNotFound = errors.New("rule preview draft not found")
	// ErrDraftExpired means the preview past its TTL and must be regenerated.
	ErrDraftExpired = errors.New("rule preview expired")
	// ErrDraftRequired means a publish carried neither a draft id nor inline rules.
	ErrDraftRequired = errors.New("publish requires a preview draft")
	// ErrInvalidRules wraps rule validation failures (bad regex, ...).
	ErrInvalidRules = errors.New("invalid rules")
)

// VersionConflictError is returned when the version a preview was built from
// no longer matches the committed rules version. It is the optimistic-concurrency
// signal for concurrent configuration changes.
type VersionConflictError struct {
	// Expected is the version the caller/draft based the preview on.
	Expected int64
	// Current is the version committed at publish time.
	Current int64
	// PreviewBound is true when the mismatch came from the stored draft's base
	// version rather than an explicit client version field.
	PreviewBound bool
}

func (e *VersionConflictError) Error() string {
	return fmt.Sprintf("rules version conflict: preview based on version %d, current version is %d", e.Expected, e.Current)
}

// SelfLockError carries the blocking self-lock report so the HTTP layer can
// render the exact paths the administrator would lose.
type SelfLockError struct {
	Report SelfLockReport
}

func (e *SelfLockError) Error() string {
	return fmt.Sprintf("candidate rules lock the administrator out of paths: %v", e.Report.BlockedPaths)
}

// SettingsStore is the persistence subset Publisher needs. *settings.Storage
// satisfies it.
type SettingsStore interface {
	Get() (*settings.Settings, error)
	Save(*settings.Settings) error
}

// Draft is a stored preview ticket. It never touches live settings: the rule
// set only becomes effective when Publish commits it.
type Draft struct {
	ID          string       `json:"id"`
	BaseVersion int64        `json:"baseVersion"`
	Rules       []rules.Rule `json:"rules"`
	Paths       []string     `json:"paths"`
	UserIDs     []uint       `json:"userIds,omitempty"`
	TTLSeconds  int          `json:"ttlSeconds"`
	CreatedAt   time.Time    `json:"createdAt"`
	ExpiresAt   time.Time    `json:"expiresAt"`
	CreatedBy   uint         `json:"createdBy"`
	Report      *Report      `json:"report,omitempty"`
}

// DraftStore keeps preview tickets in memory. Drafts are intentionally not
// persisted: a preview is a short-lived analysis artifact, and restarting the
// process invalidates outstanding previews (publish then asks for a fresh one),
// which is the safe direction.
type DraftStore struct {
	mu     sync.Mutex
	drafts map[string]*Draft
	ttl    time.Duration
	now    func() time.Time
}

// DraftOption configures a DraftStore.
type DraftOption func(*DraftStore)

// WithTTL overrides the default draft lifetime.
func WithTTL(ttl time.Duration) DraftOption {
	return func(s *DraftStore) { s.ttl = ttl }
}

// WithClock injects the clock (used by deterministic expiry tests).
func WithClock(now func() time.Time) DraftOption {
	return func(s *DraftStore) {
		if now != nil {
			s.now = now
		}
	}
}

// NewDraftStore creates an empty draft registry.
func NewDraftStore(opts ...DraftOption) *DraftStore {
	s := &DraftStore{
		drafts: map[string]*Draft{},
		ttl:    DefaultDraftTTL,
		now:    time.Now,
	}
	for _, opt := range opts {
		opt(s)
	}
	return s
}

// Now returns the store's clock.
func (s *DraftStore) Now() time.Time {
	s.mu.Lock()
	now := s.now
	s.mu.Unlock()
	if now == nil {
		return time.Now()
	}
	return now()
}

// NewDraftID generates an unguessable draft identifier.
func NewDraftID() string {
	b := make([]byte, 12)
	if _, err := rand.Read(b); err != nil {
		// rand.Read on the system entropy source failing is exceptional; fall
		// back to a time-based id rather than panicking the request.
		return fmt.Sprintf("drf-%d", time.Now().UnixNano())
	}
	return "drf_" + hex.EncodeToString(b)
}

// Create stores d, assigning its ID (when empty) and timestamps from the
// store clock. It returns the stored draft.
func (s *DraftStore) Create(d *Draft) *Draft {
	s.mu.Lock()
	defer s.mu.Unlock()

	// Opportunistically evict expired tickets so abandoned previews cannot
	// accumulate; admin preview calls are low-frequency.
	now := s.now()
	for id, existing := range s.drafts {
		if now.After(existing.ExpiresAt) {
			delete(s.drafts, id)
		}
	}

	if d.ID == "" {
		d.ID = NewDraftID()
	}
	if d.CreatedAt.IsZero() {
		d.CreatedAt = now
	}
	ttl := d.TTLSeconds
	if ttl <= 0 {
		ttl = int(s.ttl / time.Second)
	}
	d.ExpiresAt = d.CreatedAt.Add(time.Duration(ttl) * time.Second)
	d.TTLSeconds = ttl
	s.drafts[d.ID] = d
	return d
}

// Get returns a live draft. An expired draft is removed and ErrDraftExpired is
// returned; an unknown id yields ErrDraftNotFound.
func (s *DraftStore) Get(id string) (*Draft, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	d, ok := s.drafts[id]
	if !ok {
		return nil, ErrDraftNotFound
	}
	if s.now().After(d.ExpiresAt) {
		delete(s.drafts, id)
		return nil, ErrDraftExpired
	}
	return d, nil
}

// Delete removes a draft (e.g. after a successful publish). It is idempotent.
func (s *DraftStore) Delete(id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.drafts, id)
}

// SweepExpired removes every expired draft. It is optional maintenance; Get
// already evicts lazily.
func (s *DraftStore) SweepExpired() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	n := 0
	for id, d := range s.drafts {
		if now.After(d.ExpiresAt) {
			delete(s.drafts, id)
			n++
		}
	}
	return n
}

// Publisher performs the version-checked, self-lock-guarded, atomic commit of
// a draft's candidate rules. A single internal mutex serializes the
// re-read → version check → save sequence inside the process, so concurrent
// publishes against the same store cannot both observe the same base version
// and overwrite each other.
type Publisher struct {
	drafts *DraftStore
	store  SettingsStore
	mu     sync.Mutex
	now    func() time.Time
}

// NewPublisher wires a publisher to its draft registry and settings store.
func NewPublisher(store SettingsStore, drafts *DraftStore) *Publisher {
	if drafts == nil {
		drafts = NewDraftStore()
	}
	return &Publisher{drafts: drafts, store: store, now: time.Now}
}

// Drafts exposes the registry (used by the preview handler).
func (p *Publisher) Drafts() *DraftStore { return p.drafts }

// PublishInput is the validated publish request.
type PublishInput struct {
	// DraftID references a preview ticket created by the preview endpoint.
	DraftID string
	// Inline is used when a caller publishes a candidate without a stored
	// ticket (tests and stateless clients). It must carry BaseVersion.
	Inline *Draft
	// ClientVersion is the version the client believes is current. If set it
	// is checked against the committed version in addition to the draft bound.
	ClientVersion *int64
	// Admin is the publishing administrator's subject (rules + permissions).
	Admin Subject
	// Probes are the administrator's own reachable paths (root + scope entries).
	Probes []string
	// FoldCase mirrors settings.Server.CaseInsensitiveFs.
	FoldCase bool
}

// PublishResult is the committed state.
type PublishResult struct {
	DraftID         string       `json:"draftId"`
	Version         int64        `json:"version"`
	PreviousVersion int64        `json:"previousVersion"`
	PublishedAt     int64        `json:"publishedAt"`
	Rules           []rules.Rule `json:"rules"`
}

// NextVersion returns the revision a save should produce. Legacy records start
// at version 0 and the first versioned publish becomes 1.
func NextVersion(current int64) int64 {
	if current <= 0 {
		return 1
	}
	return current + 1
}

// Publish runs the full validation and commit pipeline. Every rejection happens
// before the single settings save, so a failed publish never changes the live
// rule set or its version.
func (p *Publisher) Publish(in PublishInput) (*PublishResult, error) {
	p.mu.Lock()
	defer p.mu.Unlock()

	var draft *Draft
	switch {
	case in.DraftID != "":
		d, err := p.drafts.Get(in.DraftID)
		if err != nil {
			return nil, err
		}
		draft = d
	case in.Inline != nil:
		draft = in.Inline
	default:
		return nil, ErrDraftRequired
	}

	// Re-read the committed settings while holding the publish lock. The
	// version check must be against the latest configuration, not the snapshot
	// the preview was computed from: a concurrent settings change (another
	// publish or a legacy settings save that bumped the version) invalidates
	// this preview.
	current, err := p.store.Get()
	if err != nil {
		return nil, fmt.Errorf("load current settings: %w", err)
	}

	if in.ClientVersion != nil && *in.ClientVersion != current.RulesVersion {
		return nil, &VersionConflictError{Expected: *in.ClientVersion, Current: current.RulesVersion}
	}
	if draft.BaseVersion != current.RulesVersion {
		return nil, &VersionConflictError{
			Expected:     draft.BaseVersion,
			Current:      current.RulesVersion,
			PreviewBound: true,
		}
	}

	// Validate and normalize the candidate before any further check so a
	// malformed rule is a 400, not a mid-commit failure.
	candidate, err := PrepareRules(draft.Rules)
	if err != nil {
		return nil, err
	}

	// Re-verify the administrator's own reachable paths against the candidate
	// combined with the admin's personal rules. This is the last gate before
	// the commit; the preview's copy is advisory only.
	lock := CheckSelfLock(current.Rules, candidate, in.Admin, in.Probes, in.FoldCase)
	if lock.Blocking {
		return nil, &SelfLockError{Report: lock}
	}

	previous := current.RulesVersion
	current.Rules = candidate
	current.RulesVersion = NextVersion(previous)
	current.RulesPublishedAt = p.now().Unix()

	// The single Save is the commit point: storm/bbolt persists the whole
	// Settings document (rules + version + timestamp) in one transaction, so
	// there is no window in which rules are new but the version is old (or
	// vice versa), and a failure leaves the previous document untouched.
	if err := p.store.Save(current); err != nil {
		return nil, fmt.Errorf("save published rules: %w", err)
	}

	if draft.ID != "" {
		p.drafts.Delete(draft.ID)
	}

	return &PublishResult{
		DraftID:         draft.ID,
		Version:         current.RulesVersion,
		PreviousVersion: previous,
		PublishedAt:     current.RulesPublishedAt,
		Rules:           candidate,
	}, nil
}
