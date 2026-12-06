//go:build unix

package files

import (
	"os"
	"syscall"
)

// statIdentity extracts the device and inode identifying info's underlying
// file, so two directory entries that merely look alike (same size and
// timestamps) still compare as different files.
func statIdentity(info os.FileInfo) (uint64, uint64, bool) {
	if st, ok := info.Sys().(*syscall.Stat_t); ok {
		return uint64(st.Dev), uint64(st.Ino), true
	}

	return 0, 0, false
}
