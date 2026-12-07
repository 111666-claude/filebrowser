package duplicates

import (
	"crypto/rand"
	"encoding/hex"
	"sync"
	"time"
)

// PlanStore keeps preview Reports server-side between Scan and Confirm. A
// confirm request references an opaque plan ID instead of echoing client
// supplied snapshots, so the re-verification always compares against the
// server's own preview record.
//
// The store is safe for concurrent use and bounds both the number of retained
// plans and their lifetime. It is intended for a single File Browser process;
// it is not replicated across instances.
type PlanStore struct {
	mu       sync.Mutex
	ttl      time.Duration
	maxPlans int
	now      func() time.Time
	plans    map[string]*storedPlan
}

type storedPlan struct {
	report    *Report
	createdAt time.Time
}

// NewPlanStore creates a store with DefaultPlanTTL and DefaultMaxPlans.
func NewPlanStore() *PlanStore {
	return NewPlanStoreWithLimits(DefaultPlanTTL, DefaultMaxPlans, time.Now)
}

// NewPlanStoreWithLimits creates a store with an explicit TTL, maximum number
// of plans and clock (clock may be nil for time.Now).
func NewPlanStoreWithLimits(ttl time.Duration, maxPlans int, now func() time.Time) *PlanStore {
	if ttl <= 0 {
		ttl = DefaultPlanTTL
	}
	if maxPlans <= 0 {
		maxPlans = DefaultMaxPlans
	}
	if now == nil {
		now = time.Now
	}
	return &PlanStore{
		ttl:      ttl,
		maxPlans: maxPlans,
		now:      now,
		plans:    make(map[string]*storedPlan),
	}
}

// Put stores report and returns its opaque plan ID.
func (s *PlanStore) Put(report *Report) string {
	id := randomPlanID()

	s.mu.Lock()
	defer s.mu.Unlock()

	s.evictExpiredLocked()
	if len(s.plans) >= s.maxPlans {
		// Drop the oldest plan to stay within the bound.
		var oldestID string
		var oldestAt time.Time
		first := true
		for pid, p := range s.plans {
			if first || p.createdAt.Before(oldestAt) {
				oldestID, oldestAt = pid, p.createdAt
				first = false
			}
		}
		delete(s.plans, oldestID)
	}
	s.plans[id] = &storedPlan{report: report, createdAt: s.now()}
	return id
}

// Get returns the report for id. Unknown IDs return ErrPlanNotFound; expired
// plans are removed and return ErrPlanExpired.
func (s *PlanStore) Get(id string) (*Report, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	p, ok := s.plans[id]
	if !ok {
		return nil, ErrPlanNotFound
	}
	if s.now().Sub(p.createdAt) > s.ttl {
		delete(s.plans, id)
		return nil, ErrPlanExpired
	}
	return p.report, nil
}

// Delete removes a plan (e.g. after a successful confirmation). It is
// idempotent.
func (s *PlanStore) Delete(id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.plans, id)
}

// Len returns the number of retained plans (mainly useful in tests).
func (s *PlanStore) Len() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.evictExpiredLocked()
	return len(s.plans)
}

func (s *PlanStore) evictExpiredLocked() {
	cutoff := s.now().Add(-s.ttl)
	for id, p := range s.plans {
		if p.createdAt.Before(cutoff) {
			delete(s.plans, id)
		}
	}
}

func randomPlanID() string {
	b := make([]byte, maxRandomPlanIDBytes)
	if _, err := rand.Read(b); err != nil {
		// crypto/rand failure is catastrophic and environmental; fall back to
		// a time-based id rather than panicking in a request path.
		return "plan-" + time.Now().Format("20060102T150405.000000000")
	}
	return hex.EncodeToString(b)
}
