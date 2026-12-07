//go:build windows

package duplicates

import "os"

// fileIdentity is unavailable on Windows without pulling in
// golang.org/x/sys/windows; the scanner records zero identity and Confirm
// falls back to size + content-digest verification, which still detects a
// replaced file whose bytes changed.
func fileIdentity(_ os.FileInfo) (dev uint64, inode uint64, ok bool) {
	return 0, 0, false
}

// sameIdentity degrades to "identity unsupported": the caller still verifies
// size and recomputes the full digest before any removal.
func sameIdentity(_ Snapshot, _ os.FileInfo) bool {
	return true
}
