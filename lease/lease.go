package lease

import "time"

// DefaultDuration is how long a checkout lasts before it expires on its own.
// A lease is meant to hold an editing claim only briefly: the holder has to
// renew it explicitly to keep it, and anyone may take over once it has expired.
const DefaultDuration = 10 * time.Minute

// Lease is an exclusive, expiring editing claim on a single file.
//
// Key is the canonical on-disk identity of the file and is what the lease is
// stored under, so two users whose scopes expose the same physical file contend
// for one lease. Path is the holder's virtual path at acquisition time, kept
// only for display.
//
// Key is persisted (storm stores records through the JSON codec, so a "-" tag
// would drop it on load); the HTTP handlers expose a redacted copy, because
// Key is an absolute host path and clients only need the virtual Path.
type Lease struct {
	Key       string `storm:"id,index" json:"key"`
	Path      string `json:"path"`
	HolderID  uint   `json:"holderID"`
	Holder    string `json:"holder"`
	Version   string `json:"version"`
	CreatedAt int64  `json:"createdAt"`
	ExpiresAt int64  `json:"expiresAt"`
}

// Expired reports whether the lease has run out at the given instant.
func (l *Lease) Expired(now time.Time) bool {
	return l.ExpiresAt <= now.UnixNano()
}
