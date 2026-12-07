//go:build !windows

package duplicates

import (
	"os"
	"syscall"
)

// fileIdentity extracts the device/inode identity of a file info on Unix-like
// platforms. The returned ok is false only when the underlying FileInfo does
// not expose a *syscall.Stat_t (e.g. an in-memory afero filesystem).
func fileIdentity(info os.FileInfo) (dev uint64, inode uint64, ok bool) {
	switch st := info.Sys().(type) {
	case *syscall.Stat_t:
		return uint64(st.Dev), st.Ino, true
	case syscall.Stat_t:
		return uint64(st.Dev), st.Ino, true
	}
	return 0, 0, false
}

// sameIdentity reports whether two preview/current identity records name the
// same on-disk file. When either side lacks a usable identity (filesystems
// that do not expose stat sys data), identity comparison is best-effort and
// the size + digest checks carry the safety guarantee.
func sameIdentity(a Snapshot, info os.FileInfo) bool {
	dev, inode, ok := fileIdentity(info)
	if !ok || (a.Dev == 0 && a.Inode == 0) {
		return true
	}
	return a.Dev == dev && a.Inode == inode
}
