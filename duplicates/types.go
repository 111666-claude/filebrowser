// Package duplicates implements a bounded, content-addressed duplicate-file
// scanner and a two-phase (preview then confirmed deletion) safe remover.
//
// The scan is deliberately two-stage:
//
//  1. Every regular file under the scanned root is enumerated (bounded by
//     Options.MaxFiles) and grouped by size. Only size groups with two or more
//     members can contain duplicates.
//  2. Only those candidate files are read and digested (bounded by
//     Options.MaxHashBytes). Files sharing a digest are reported as one
//     Duplicate group, together with the actual virtual paths and the bytes
//     reclaimable by keeping a single copy.
//
// Confirmation is a separate, explicit step. Every deletion target is
// re-verified immediately before removal: its filesystem identity
// (device/inode), size and content digest must still match the snapshot taken
// during the preview, and the path must still pass the supplied rule checker
// and delete authorization. A file that was replaced after the preview (new
// inode or changed content) is never removed; it is reported as a skipped
// item. Failures for individual files are collected and reported instead of
// aborting the batch.
package duplicates

import (
	"errors"
	"time"
)

// Algorithm names accepted by Options.Algorithm.
const (
	AlgorithmSHA256 = "sha256"
	AlgorithmSHA1   = "sha1"
	AlgorithmMD5    = "md5"
	AlgorithmSHA512 = "sha512"
)

// Default bounds. They keep a scan bounded on a large user root while staying
// generous enough for ordinary home directories. Callers may lower them via
// Options; the HTTP layer additionally clamps client-supplied values.
const (
	DefaultMaxFiles      = 100_000
	DefaultMaxFileSize   = int64(2) << 30 // 2 GiB: larger files are skipped
	DefaultMaxHashBytes  = int64(8) << 30 // 8 GiB of content may be read
	DefaultMaxGroups     = 2_000
	DefaultPlanTTL       = 10 * time.Minute
	DefaultMaxPlans      = 64
	maxRandomPlanIDBytes = 32
)

// Outcome statuses for a single deletion target.
const (
	StatusDeleted = "deleted" // the file was removed
	StatusSkipped = "skipped" // verification/authorization refused the removal
	StatusFailed  = "failed"  // removal was attempted and the filesystem errored
)

// Machine-readable reasons explaining why an item was not deleted.
const (
	ReasonMissing          = "missing"          // path no longer exists
	ReasonNotRegular       = "not-regular-file" // replaced by a directory/special file/symlink
	ReasonIdentityChanged  = "identity-changed" // device/inode (or size) differs from the preview snapshot
	ReasonDigestChanged    = "digest-changed"   // recomputed content digest differs
	ReasonRuleDenied       = "rules-denied"     // the current rule checker rejects the path
	ReasonNotAuthorized    = "not-authorized"   // the caller may not delete this path
	ReasonVerifyFailed     = "verification-failed"
	ReasonKeeperMissing    = "keeper-missing" // group keeper disappeared
	ReasonKeeperChanged    = "keeper-changed" // keeper no longer matches the preview group
	ReasonKeeperRuleDenied = "keeper-rules-denied"
	ReasonDeleteFailed     = "delete-failed" // fs.Remove returned an error
	ReasonUnknownGroup     = "unknown-group"
	ReasonInvalidKeeper    = "invalid-keeper"
)

// Limit kinds recorded in Report.Limits when a bound cut the scan short.
const (
	LimitMaxFiles     = "max-files"
	LimitMaxFileSize  = "max-file-size"
	LimitMaxHashBytes = "max-hash-bytes"
	LimitMaxGroups    = "max-groups"
)

// Sentinel errors returned by Confirm for malformed requests. Per-file
// problems are never returned as errors: they land in Result.
var (
	// ErrInvalidOptions is returned when scan options are unusable.
	ErrInvalidOptions = errors.New("duplicates: invalid scan options")
	// ErrInvalidPlan is returned when a confirm request references a report
	// that is missing or malformed.
	ErrInvalidPlan = errors.New("duplicates: invalid deletion plan")
	// ErrPlanNotFound is returned by PlanStore when a plan ID is unknown.
	ErrPlanNotFound = errors.New("duplicates: plan not found")
	// ErrPlanExpired is returned by PlanStore when a plan passed its TTL.
	ErrPlanExpired = errors.New("duplicates: plan expired")
)

// PathChecker decides whether a virtual slash-separated path is visible to the
// scan / allowed for deletion. The repo's rules.Checker satisfies it.
type PathChecker interface {
	Check(path string) bool
}

// PermissionFunc authorizes deletion of a single virtual path. Returning
// false refuses the item without attempting removal. A nil func allows all
// paths (the caller is expected to enforce its own authentication).
type PermissionFunc func(path string) bool

// Options controls a Scan. Zero values are replaced by the Default* constants
// via Normalize.
type Options struct {
	// Root is the virtual directory to scan, slash-separated and relative to
	// the filesystem passed to Scanner.Scan. "" or "/" means the whole
	// filesystem (the user's root in File Browser).
	Root string

	// Algorithm selects the digest. One of sha256 (default), sha1, md5,
	// sha512.
	Algorithm string

	// MaxFiles bounds the number of regular files enumerated. Once exceeded
	// the walk stops and a Limit{Kind: LimitMaxFiles} is recorded.
	MaxFiles int

	// MaxFileSize excludes regular files larger than this from grouping.
	// Files over the cap are counted and reported via Limit{Kind:
	// LimitMaxFileSize} but never hashed.
	MaxFileSize int64

	// MaxHashBytes bounds the total number of content bytes read while
	// computing digests. Whole size-collision buckets are admitted only when
	// their full cost fits the remaining budget, so every returned group is
	// complete. Excluded buckets are recorded via Limit{Kind:
	// LimitMaxHashBytes}.
	MaxHashBytes int64

	// MaxGroups bounds the number of reported groups. Groups are ordered by
	// reclaimable bytes descending, so the most valuable groups survive the
	// cap.
	MaxGroups int

	// Checker filters paths using File Browser access rules. Nil checks
	// everything. Directories rejected by the checker are not descended.
	Checker PathChecker

	// Now is injected for deterministic timestamps in tests. Nil uses
	// time.Now.
	Now func() time.Time
}

// Normalize fills zero-valued fields with defaults and validates the
// algorithm. It returns a copy so callers' structs are not mutated.
func (o Options) Normalize() (Options, error) {
	n := o
	if n.Root == "" {
		n.Root = "/"
	}
	if n.Algorithm == "" {
		n.Algorithm = AlgorithmSHA256
	}
	switch n.Algorithm {
	case AlgorithmSHA256, AlgorithmSHA1, AlgorithmMD5, AlgorithmSHA512:
	default:
		return n, &InvalidOptionError{Algorithm: o.Algorithm}
	}
	if n.MaxFiles == 0 {
		n.MaxFiles = DefaultMaxFiles
	}
	if n.MaxFiles < 0 {
		return n, &InvalidOptionError{Field: "MaxFiles"}
	}
	if n.MaxFileSize == 0 {
		n.MaxFileSize = DefaultMaxFileSize
	}
	if n.MaxFileSize < 0 {
		return n, &InvalidOptionError{Field: "MaxFileSize"}
	}
	if n.MaxHashBytes == 0 {
		n.MaxHashBytes = DefaultMaxHashBytes
	}
	if n.MaxHashBytes < 0 {
		return n, &InvalidOptionError{Field: "MaxHashBytes"}
	}
	if n.MaxGroups == 0 {
		n.MaxGroups = DefaultMaxGroups
	}
	if n.MaxGroups < 0 {
		return n, &InvalidOptionError{Field: "MaxGroups"}
	}
	if n.Now == nil {
		n.Now = time.Now
	}
	return n, nil
}

// InvalidOptionError describes an unusable Options value.
type InvalidOptionError struct {
	Algorithm string
	Field     string
}

func (e *InvalidOptionError) Error() string {
	if e.Algorithm != "" {
		return ErrInvalidOptions.Error() + ": unsupported algorithm " + e.Algorithm
	}
	return ErrInvalidOptions.Error() + ": invalid " + e.Field
}

// Unwrap makes errors.Is(err, ErrInvalidOptions) succeed for option errors.
func (e *InvalidOptionError) Unwrap() error { return ErrInvalidOptions }

// Snapshot is the preview-time identity record embedded in every Entry. It is
// the proof Confirm re-checks against the live filesystem.
type Snapshot struct {
	// Dev and Inode identify the exact on-disk file (where the platform
	// exposes them; zero on platforms/FSs that do not).
	Dev   uint64 `json:"dev"`
	Inode uint64 `json:"inode"`
	// Size is the byte length at preview time.
	Size int64 `json:"size"`
	// ModTimeUnixNano is the modification time at preview time.
	ModTimeUnixNano int64 `json:"modTimeUnixNano"`
	// Mode is the os.FileMode bits at preview time.
	Mode uint32 `json:"mode"`
	// Digest is the content digest computed at preview time.
	Digest string `json:"digest"`
}

// Entry is one file inside a duplicate Group.
type Entry struct {
	// Path is the slash-separated virtual path relative to the scanner's
	// filesystem root (e.g. "/photos/copy.jpg"). This is the path callers
	// pass back to Confirm and to the user filesystem.
	Path string `json:"path"`
	// Name is the base name.
	Name string `json:"name"`
	// Dir is the containing virtual directory ("/" for root-level files).
	Dir string `json:"dir"`
	// Size is the file length in bytes.
	Size int64 `json:"size"`
	// ModTime is the preview modification time.
	ModTime time.Time `json:"modified"`
	// Mode is the file mode.
	Mode uint32 `json:"mode"`
	// Digest is the hex content digest (Group.Digest).
	Digest string `json:"digest"`
	// Snapshot carries the identity proof used by Confirm.
	Snapshot Snapshot `json:"snapshot"`
}

// Group is a set of files with identical content (same size and digest).
type Group struct {
	// ID is the stable group identifier: the digest itself.
	ID string `json:"id"`
	// Digest is the shared hex digest.
	Digest string `json:"digest"`
	// Size is the shared file size.
	Size int64 `json:"size"`
	// Count is the number of members.
	Count int `json:"count"`
	// ReclaimableBytes is Size*(Count-1): the space freed by keeping exactly
	// one copy.
	ReclaimableBytes int64 `json:"reclaimableBytes"`
	// SuggestedKeeper is the deterministic default retained path (shallowest,
	// then shortest, then lexicographically first).
	SuggestedKeeper string `json:"suggestedKeeper"`
	// Entries are the group members sorted by Path.
	Entries []*Entry `json:"entries"`
}

// Limit records a bound that truncated the scan or excluded candidates.
type Limit struct {
	Kind     string `json:"kind"`
	Limit    int64  `json:"limit"`
	Observed int64  `json:"observed"`
	Message  string `json:"message"`
}

// Report is the immutable preview result of a Scan. It is safe to hand to
// Confirm in the same process or to serialize for a client that echoes it.
type Report struct {
	Root      string `json:"root"`
	Algorithm string `json:"algorithm"`
	// Groups are the duplicate groups, ordered by ReclaimableBytes desc and
	// then Digest.
	Groups []*Group `json:"groups"`

	// FileCount is the number of regular files enumerated that passed the
	// checker (within MaxFiles).
	FileCount int `json:"fileCount"`
	// RuleSkipped is the number of files hidden by the checker.
	RuleSkipped int `json:"ruleSkipped"`
	// SymlinksSkipped counts symlinks (never candidates by design).
	SymlinksSkipped int `json:"symlinksSkipped"`
	// OtherSkipped counts non-regular files (devices, pipes, sockets, …).
	OtherSkipped int `json:"otherSkipped"`
	// OversizeSkipped counts regular files above MaxFileSize.
	OversizeSkipped int `json:"oversizeSkipped"`
	// CandidateCount is the number of files in size-collision buckets that
	// were actually digested.
	CandidateCount int `json:"candidateCount"`
	// HashedBytes is the total content bytes read for digests.
	HashedBytes int64 `json:"hashedBytes"`

	// DuplicateFileCount is the total number of entries across Groups.
	DuplicateFileCount int `json:"duplicateFileCount"`
	// ReclaimableBytes is the sum of Group.ReclaimableBytes.
	ReclaimableBytes int64 `json:"reclaimableBytes"`

	// Limits describes any enforced bounds that affected completeness.
	Limits []Limit `json:"limits,omitempty"`

	// Warnings carries non-fatal scan problems (unreadable directories or
	// files that could not be hashed). The affected files/groups are omitted.
	Warnings []string `json:"warnings,omitempty"`

	GeneratedAt time.Time `json:"generatedAt"`
}

// ConfirmOptions controls Confirm.
type ConfirmOptions struct {
	// Keep maps group ID to the path of the copy that must be retained. A
	// group absent from the map uses Group.SuggestedKeeper. The keeper path
	// must be one of the group's entries.
	Keep map[string]string

	// Checker re-evaluates every target and the keeper at confirmation time.
	// It should be the same rules.Checker used for the scan so rule changes
	// are honored. Nil allows all paths.
	Checker PathChecker

	// CanDelete is an optional per-path authorization (e.g. the user's
	// Perm.Delete flag). Returning false skips the item with
	// ReasonNotAuthorized.
	CanDelete PermissionFunc

	// BeforeVerify is an optional hook invoked immediately before each
	// target's re-verification, with the target entry. It exists for
	// deterministic concurrency tests and operational logging; production
	// callers leave it nil.
	BeforeVerify func(groupID string, e *Entry)

	// Remove optionally overrides the actual unlink of a verified target.
	// When nil, fsys.Remove(path) is used. File Browser's HTTP layer passes a
	// closure that runs the configured before/after "delete" hooks around the
	// removal, so batch cleanup obeys the same hook contract as the regular
	// delete endpoint. The callback must remove exactly the given path; a
	// non-nil error is recorded as a failed item and the batch continues.
	Remove func(path string) error
}

// ItemResult is the per-file outcome of a confirmation.
type ItemResult struct {
	GroupID    string `json:"groupId"`
	Path       string `json:"path"`
	Size       int64  `json:"size"`
	Status     string `json:"status"`
	Reason     string `json:"reason,omitempty"`
	Error      string `json:"error,omitempty"`
	FreedBytes int64  `json:"freedBytes,omitempty"`
}

// GroupResult summarizes one group's confirmation.
type GroupResult struct {
	GroupID        string       `json:"groupId"`
	Digest         string       `json:"digest"`
	Keeper         string       `json:"keeper"`
	KeeperVerified bool         `json:"keeperVerified"`
	Blocked        bool         `json:"blocked"`
	BlockReason    string       `json:"blockReason,omitempty"`
	Items          []ItemResult `json:"items"`
}

// Result is the outcome of a Confirm call. Well-formed requests always return
// a non-nil Result even when every deletion was refused or failed; inspect the
// per-item statuses to report undeleted files.
type Result struct {
	Groups       []GroupResult `json:"groups"`
	DeletedCount int           `json:"deletedCount"`
	SkippedCount int           `json:"skippedCount"`
	FailedCount  int           `json:"failedCount"`
	FreedBytes   int64         `json:"freedBytes"`
}
