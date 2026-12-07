package fbhttp

import "os"

// identityFromInfo captures the stable identity of a directory entry. On
// Unix the device and inode uniquely identify the file even if its name is
// changed out of band; size and modification time are portable fallbacks and
// are always compared.
func identityFromInfo(info os.FileInfo) BatchFileIdentity {
	id := BatchFileIdentity{
		Size:    info.Size(),
		ModTime: info.ModTime(),
	}
	if dev, ino, ok := statIdentity(info); ok {
		id.Dev = dev
		id.Ino = ino
	}
	return id
}

// identitiesMatch reports whether two identities describe the same file.
// When both sides carry device/inode they must agree; size and mtime must
// always agree (mtime compared with time.Equal so JSON's RFC3339 round-trip
// and monotonic-clock stripping do not cause false mismatches).
func identitiesMatch(a, b BatchFileIdentity) bool {
	if a.Size != b.Size || !a.ModTime.Equal(b.ModTime) {
		return false
	}
	if a.Dev != 0 && b.Dev != 0 && (a.Dev != b.Dev || a.Ino != b.Ino) {
		return false
	}
	return true
}
