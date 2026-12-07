//go:build !unix

package fbhttp

import "os"

// statIdentity is unavailable on non-Unix platforms; identity verification
// falls back to size and modification time.
func statIdentity(_ os.FileInfo) (dev uint64, ino uint64, ok bool) {
	return 0, 0, false
}
