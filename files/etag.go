package files

import (
	"fmt"
	"os"
)

// ETag returns a strong entity tag for info. It captures the file's identity
// (device and inode, on platforms that expose them) together with its current
// version (modification time and size), so a delete-and-recreate — or a
// symlink retargeted to a look-alike file with the same size and timestamps —
// still yields a different tag. For a directory the modification time reflects
// children being added or removed, so the tag also changes when the listing a
// client previewed is no longer current.
func ETag(info os.FileInfo) string {
	if dev, ino, ok := statIdentity(info); ok {
		return fmt.Sprintf(`"%x-%x-%x-%x"`, dev, ino, info.ModTime().UnixNano(), info.Size())
	}

	return fmt.Sprintf(`"%x%x"`, info.ModTime().UnixNano(), info.Size())
}
