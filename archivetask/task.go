// Package archivetask implements user-initiated, asynchronous ZIP archive
// jobs.
//
// A task freezes a permission-checked manifest of filesystem entries at
// creation time. A background worker streams the entries into a ZIP file in a
// private artifact directory, reports progress through the task record, and
// atomically publishes the finished archive. Tasks are persisted so that a
// process restart can reconcile them, and completed archives are claimable
// only by their owner until their time-to-live expires.
package archivetask

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"path"
	"strings"
	"time"

	"github.com/spf13/afero"
)

// Status is the lifecycle state of an archive task.
type Status string

const (
	// StatusQueued means the task is persisted and waiting for a worker slot.
	StatusQueued Status = "queued"
	// StatusRunning means a worker is currently building the archive.
	StatusRunning Status = "running"
	// StatusSucceeded means the archive was finalized and is claimable.
	StatusSucceeded Status = "succeeded"
	// StatusFailed means generation aborted (e.g. a frozen entry vanished).
	StatusFailed Status = "failed"
	// StatusCanceled means the owner canceled the task before completion.
	StatusCanceled Status = "canceled"
	// StatusExpired means a succeeded archive passed its claim deadline and
	// its artifact was removed.
	StatusExpired Status = "expired"
)

const (
	// DefaultTTL is how long a finished archive remains claimable.
	DefaultTTL = 24 * time.Hour
	// DefaultSweepInterval is how often expired artifacts are reclaimed.
	DefaultSweepInterval = time.Minute
	// DefaultConcurrency bounds concurrent archive builds per manager.
	DefaultConcurrency = 2
	// maxErrorLength caps the persisted failure message.
	maxErrorLength = 500
)

// Sentinel errors returned by the manager and store.
var (
	ErrNotFound      = errors.New("archive task not found")
	ErrNotOwned      = errors.New("archive task is owned by another user")
	ErrNotReady      = errors.New("archive task is not ready for download")
	ErrExpired       = errors.New("archive task has expired")
	ErrConflict      = errors.New("archive task state does not allow this operation")
	ErrEmptyManifest = errors.New("archive manifest contains no entries")
)

// Entry is one frozen archive member. Source is the path relative to the
// user's filesystem root (the same convention used by the raw download API);
// Name is the sanitized, slash-separated path inside the ZIP.
type Entry struct {
	Source  string    `json:"source"`
	Name    string    `json:"name"`
	IsDir   bool      `json:"isDir"`
	Size    int64     `json:"size"`
	ModTime time.Time `json:"modTime"`
	Mode    uint32    `json:"mode"`
}

// Task is the persisted state of one asynchronous archive job.
type Task struct {
	ID       string `json:"id" storm:"id"`
	UserID   uint   `json:"userId" storm:"index"`
	DedupKey string `json:"dedupKey,omitempty" storm:"index"`

	// Name is the suggested download file name (including the .zip suffix).
	Name string `json:"name"`
	// Algo is the archive algorithm. Only "zip" is supported by async tasks.
	Algo string `json:"algo"`

	Status Status `json:"status" storm:"index"`

	// Entries is the frozen, permission-checked manifest. It is never mutated
	// after creation; the worker reads it while building the archive.
	Entries []Entry `json:"entries"`

	Total          int   `json:"total"`
	Processed      int   `json:"processed"`
	TotalBytes     int64 `json:"totalBytes"`
	ProcessedBytes int64 `json:"processedBytes"`
	ArtifactSize   int64 `json:"artifactSize,omitempty"`

	// Attempt counts (re)tries of the same task ID. Retry reuses the ID and
	// therefore the single artifact slot.
	Attempt int `json:"attempt"`

	Error string `json:"error,omitempty"`

	CreatedAt  time.Time  `json:"createdAt"`
	UpdatedAt  time.Time  `json:"updatedAt"`
	StartedAt  *time.Time `json:"startedAt,omitempty"`
	FinishedAt *time.Time `json:"finishedAt,omitempty"`
	ExpiresAt  *time.Time `json:"expiresAt,omitempty"`
}

// Progress returns the 0..1 completion fraction based on entries.
func (t *Task) Progress() float64 {
	if t.Total <= 0 {
		if t.Status == StatusSucceeded {
			return 1
		}
		return 0
	}
	p := float64(t.Processed) / float64(t.Total)
	if p < 0 {
		return 0
	}
	if p > 1 {
		return 1
	}
	return p
}

// FsUser is the minimal view of a user the worker needs. The HTTP layer
// adapts *users.User to this so the package stays free of the users package.
type FsUser struct {
	ID       uint
	Download bool
	Fs       afero.Fs
}

// Spec is the immutable creation input.
type Spec struct {
	UserID  uint
	Algo    string
	Name    string
	Entries []Entry
}

// DedupKey returns a stable hash identifying identical archive requests for
// one user. Identical requests collapse onto a single task so repeated
// submissions can never produce two downloadable results.
func DedupKey(userID uint, algo string, entries []Entry) string {
	h := sha256.New()
	fmt.Fprintf(h, "%d\x00%s\x00%d\n", userID, algo, len(entries))
	for _, e := range entries {
		fmt.Fprintf(h, "%s\x00%s\x00%d\x00%t\n", e.Source, e.Name, e.Size, e.IsDir)
	}
	return hex.EncodeToString(h.Sum(nil))
}

// NewID returns an unguessable task identifier (128 random bits, hex encoded).
func NewID() (string, error) {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

// SafeArchiveName reports whether name is a root-relative, clean slash path
// that cannot escape the extraction directory. It is the defense-in-depth
// check applied both while freezing the manifest and while writing the ZIP.
func SafeArchiveName(name string) bool {
	if name == "" || strings.HasPrefix(name, "/") || strings.Contains(name, "\\") {
		return false
	}
	return path.Clean("/"+name) == "/"+name
}

// truncateError caps persisted error text.
func truncateError(s string) string {
	s = strings.TrimSpace(s)
	if len(s) > maxErrorLength {
		return s[:maxErrorLength] + "…"
	}
	return s
}
