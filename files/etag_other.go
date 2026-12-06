//go:build !unix

package files

import "os"

// statIdentity has no portable source of file identity outside unix
// platforms; the tag falls back to version (modification time and size) only.
func statIdentity(_ os.FileInfo) (uint64, uint64, bool) {
	return 0, 0, false
}
