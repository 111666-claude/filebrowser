package fileutils

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"

	"github.com/spf13/afero"
)

// MoveFile moves file from src to dst, replacing dst if it already exists.
// By default the rename filesystem system call is used. If src and dst point
// to different volumes the file copy is used as a fallback.
func MoveFile(afs afero.Fs, src, dst string, fileMode, dirMode fs.FileMode) error {
	if afs.Rename(src, dst) == nil {
		return nil
	}
	// fallback
	err := Copy(afs, src, dst, fileMode, dirMode)
	if err != nil {
		_ = afs.Remove(dst)
		return err
	}
	if err := afs.RemoveAll(src); err != nil {
		return err
	}
	return nil
}

// MoveFileNoOverwrite moves file from src to dst without ever replacing an
// existing dst: it returns os.ErrExist when dst is taken and leaves both src
// and dst untouched. A rename syscall is preferred; when it is not possible
// (cross-device move, or a filesystem without rename support) the copy-then-
// delete fallback is used. The fallback writes to a unique sibling temp path
// and only moves the completed copy into place at the end, so neither a
// collision nor a mid-copy failure can truncate an existing dst, and the
// source is removed only once the destination data is fully in place.
//
// The existence probe and the move are coordinated by the caller through its
// rename lock, which serializes all no-overwrite moves in the process. An
// out-of-band actor creating dst in the remaining window is still caught by
// the pre-move checks and reported as os.ErrExist rather than overwritten.
func MoveFileNoOverwrite(afs afero.Fs, src, dst string, fileMode, dirMode fs.FileMode) error {
	if taken, err := pathExists(afs, dst); err != nil {
		return err
	} else if taken {
		return os.ErrExist
	}

	if err := afs.Rename(src, dst); err == nil {
		return nil
	}

	return moveByCopyNoOverwrite(afs, src, dst, fileMode, dirMode)
}

// moveByCopyNoOverwrite is the cross-device fallback for MoveFileNoOverwrite.
// It never opens dst for writing: the data is copied to a unique sibling temp
// path first and only renamed to dst after a final existence check.
func moveByCopyNoOverwrite(afs afero.Fs, src, dst string, fileMode, dirMode fs.FileMode) error {
	// A dst may have appeared after MoveFileNoOverwrite's first probe.
	if taken, err := pathExists(afs, dst); err != nil {
		return err
	} else if taken {
		return os.ErrExist
	}

	tmp, err := freeTempPath(afs, filepath.Dir(dst), filepath.Base(dst))
	if err != nil {
		return err
	}

	if err := Copy(afs, src, tmp, fileMode, dirMode); err != nil {
		_ = afs.RemoveAll(tmp)
		return err
	}

	// Rename would silently replace a dst created while the copy was running.
	// Re-check, then swap the completed temp copy into place. On collision the
	// temp copy is discarded and the source is left untouched so the caller can
	// retry with another suffix.
	if taken, err := pathExists(afs, dst); err != nil {
		_ = afs.RemoveAll(tmp)
		return err
	} else if taken {
		_ = afs.RemoveAll(tmp)
		return os.ErrExist
	}

	if err := afs.Rename(tmp, dst); err != nil {
		_ = afs.RemoveAll(tmp)
		return err
	}

	return afs.RemoveAll(src)
}

// pathExists reports whether name exists, separating "does not exist" from
// real stat errors.
func pathExists(afs afero.Fs, name string) (bool, error) {
	_, err := afs.Stat(name)
	if err == nil {
		return true, nil
	}
	if os.IsNotExist(err) {
		return false, nil
	}
	return false, err
}

// freeTempPath returns a sibling path of name in dir that does not exist on
// afs. The random suffix makes collisions between concurrent moves (and with
// user-created files) practically impossible; the existence probe is a second
// line of defense for filesystems that do not provide exclusive creation.
func freeTempPath(afs afero.Fs, dir, name string) (string, error) {
	raw := make([]byte, 8)
	for range 4 {
		if _, err := rand.Read(raw); err != nil {
			return "", err
		}
		candidate := path.Join(dir, fmt.Sprintf(".%s.tmp-%s", name, hex.EncodeToString(raw)))
		if taken, err := pathExists(afs, candidate); err != nil {
			return "", err
		} else if !taken {
			return candidate, nil
		}
	}
	return "", os.ErrExist
}

// CopyFile copies a file from source to dest and returns
// an error if any.
func CopyFile(afs afero.Fs, source, dest string, fileMode, dirMode fs.FileMode) error {
	// Open the source file.
	src, err := afs.Open(source)
	if err != nil {
		return err
	}
	defer src.Close()

	// Makes the directory needed to create the dst
	// file.
	err = afs.MkdirAll(filepath.Dir(dest), dirMode)
	if err != nil {
		return err
	}

	// Create the destination file.
	dst, err := afs.OpenFile(dest, os.O_RDWR|os.O_CREATE|os.O_TRUNC, fileMode)
	if err != nil {
		return err
	}
	defer dst.Close()

	// Copy the contents of the file.
	_, err = io.Copy(dst, src)
	if err != nil {
		return err
	}

	// Copy the mode
	info, err := afs.Stat(source)
	if err != nil {
		return err
	}
	err = afs.Chmod(dest, info.Mode())
	if err != nil {
		return err
	}

	return nil
}

// CommonPrefix returns common directory path of provided files
func CommonPrefix(sep byte, paths ...string) string {
	// Handle special cases.
	switch len(paths) {
	case 0:
		return ""
	case 1:
		return path.Clean(paths[0])
	}

	// Note, we treat string as []byte, not []rune as is often
	// done in Go. (And sep as byte, not rune). This is because
	// most/all supported OS' treat paths as string of non-zero
	// bytes. A filename may be displayed as a sequence of Unicode
	// runes (typically encoded as UTF-8) but paths are
	// not required to be valid UTF-8 or in any normalized form
	// (e.g. "é" (U+00C9) and "é" (U+0065,U+0301) are different
	// file names.
	c := []byte(path.Clean(paths[0]))

	// We add a trailing sep to handle the case where the
	// common prefix directory is included in the path list
	// (e.g. /home/user1, /home/user1/foo, /home/user1/bar).
	// path.Clean will have cleaned off trailing / separators with
	// the exception of the root directory, "/" (in which case we
	// make it "//", but this will get fixed up to "/" below).
	c = append(c, sep)

	// Ignore the first path since it's already in c
	for _, v := range paths[1:] {
		// Clean up each path before testing it
		v = path.Clean(v) + string(sep)

		// Find the first non-common byte and truncate c
		if len(v) < len(c) {
			c = c[:len(v)]
		}
		for i := 0; i < len(c); i++ {
			if v[i] != c[i] {
				c = c[:i]
				break
			}
		}
	}

	// Remove trailing non-separator characters and the final separator
	for i := len(c) - 1; i >= 0; i-- {
		if c[i] == sep {
			c = c[:i]
			break
		}
	}

	return string(c)
}
