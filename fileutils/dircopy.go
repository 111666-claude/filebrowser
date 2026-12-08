package fileutils

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"strings"
	"time"

	"github.com/spf13/afero"
)

// DirCopyEntry describes a single item of a directory copy plan. Path is
// relative to the copy root ("" is the root directory itself) and uses
// slashes as separators.
type DirCopyEntry struct {
	Path    string      `json:"path"`
	IsDir   bool        `json:"isDir"`
	Size    int64       `json:"size"`
	Mode    fs.FileMode `json:"mode"`
	ModTime time.Time   `json:"modTime"`
}

// DirCopyPlan is the preview of a directory copy: the full source manifest
// plus everything a caller needs to decide whether the copy is viable.
// Conflicts and Problems hold destination-relative paths / human-readable
// descriptions; a plan is committable only when both are empty and the
// destination has enough free space (when that could be determined).
type DirCopyPlan struct {
	Source       string         `json:"source"`
	Dest         string         `json:"destination"`
	Entries      []DirCopyEntry `json:"entries"`
	Conflicts    []string       `json:"conflicts,omitempty"`
	Problems     []string       `json:"problems,omitempty"`
	TotalBytes   int64          `json:"totalBytes"`
	FreeBytes    uint64         `json:"freeBytes,omitempty"`
	HasFreeBytes bool           `json:"hasFreeBytes"`
}

var (
	// ErrCopySourceChanged is returned when the source tree no longer matches
	// the previewed manifest at commit time.
	ErrCopySourceChanged = errors.New("source tree changed since the copy was previewed")
	// ErrCopyNotViable is returned when a commit is attempted on a plan whose
	// preview reported blocking problems (unreadable sources, escaping
	// symlinks, …).
	ErrCopyNotViable = errors.New("copy preview reported blocking problems")
	// ErrCopyNoSpace is returned when the destination filesystem does not have
	// enough free space for the copy.
	ErrCopyNoSpace = errors.New("insufficient free space at the destination")
)

// PreviewDirCopy walks the source directory and builds a plan for copying it
// to dst, without creating or modifying anything. It lists the destination
// paths that already exist (Conflicts), the source items that cannot be read
// or whose symlinks escape the filesystem's scope (Problems), and the space
// the copy needs. freeSpace, when not nil, is called with the destination's
// parent directory to report the available bytes there; a nil freeSpace (or
// an error from it) skips the space check.
func PreviewDirCopy(afs afero.Fs, src, dst string, freeSpace func(dir string) (uint64, error)) (*DirCopyPlan, error) {
	src = path.Clean("/" + src)
	dst = path.Clean("/" + dst)
	if src == "/" || dst == "/" || src == dst {
		return nil, os.ErrInvalid
	}
	if strings.HasPrefix(dst, src+"/") {
		// Copying a directory into itself is meaningless.
		return nil, os.ErrInvalid
	}

	info, err := afs.Stat(src)
	if err != nil {
		return nil, err
	}
	if !info.IsDir() {
		return nil, fmt.Errorf("%s is not a directory: %w", src, os.ErrInvalid)
	}

	plan := &DirCopyPlan{Source: src, Dest: dst}

	if exists, err := existsPath(afs, dst); err != nil {
		return nil, err
	} else if exists {
		plan.Conflicts = append(plan.Conflicts, "")
	}

	err = afero.Walk(afs, src, func(p string, fi fs.FileInfo, walkErr error) error {
		rel := strings.TrimPrefix(strings.TrimPrefix(p, src), "/")
		if walkErr != nil {
			plan.Problems = append(plan.Problems, fmt.Sprintf("%s: %v", rel, walkErr))
			return nil
		}

		entry := DirCopyEntry{
			Path:    rel,
			IsDir:   fi.IsDir(),
			Size:    fi.Size(),
			Mode:    fi.Mode(),
			ModTime: fi.ModTime(),
		}

		// A symlink is copied (dereferenced) only when its target stays
		// inside the user's scope: Stat goes through the scoped filesystem's
		// guard, so an escaping link is reported here instead of being
		// dereferenced at commit time.
		if fi.Mode()&os.ModeSymlink != 0 {
			resolved, statErr := afs.Stat(p)
			if statErr != nil {
				plan.Problems = append(plan.Problems, fmt.Sprintf("%s: symlink cannot be resolved within scope: %v", rel, statErr))
				return nil
			}
			if resolved.IsDir() {
				plan.Problems = append(plan.Problems, fmt.Sprintf("%s: symlink to a directory is not supported", rel))
				return nil
			}
			entry.IsDir = false
			entry.Size = resolved.Size()
			entry.Mode = resolved.Mode()
			entry.ModTime = resolved.ModTime()
		}

		if !entry.IsDir {
			// Verify the source is actually readable so permission problems
			// surface in the preview instead of mid-commit.
			f, openErr := afs.Open(p)
			if openErr != nil {
				plan.Problems = append(plan.Problems, fmt.Sprintf("%s: %v", rel, openErr))
				return nil
			}
			_ = f.Close()
			plan.TotalBytes += entry.Size
		}

		plan.Entries = append(plan.Entries, entry)

		if rel != "" {
			if exists, existErr := existsPath(afs, joinPath(dst, rel)); existErr != nil {
				return existErr
			} else if exists {
				plan.Conflicts = append(plan.Conflicts, rel)
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}

	if freeSpace != nil {
		if free, ferr := freeSpace(path.Dir(dst)); ferr == nil {
			plan.FreeBytes = free
			plan.HasFreeBytes = true
		}
	}

	return plan, nil
}

// OK reports whether the plan can be committed: no conflicts, no problems
// and (when known) enough free space at the destination.
func (p *DirCopyPlan) OK() bool {
	return p != nil && len(p.Conflicts) == 0 && len(p.Problems) == 0 &&
		(!p.HasFreeBytes || uint64(p.TotalBytes) <= p.FreeBytes)
}

// CommitDirCopy executes a previously previewed plan. The source manifest and
// the target state are re-verified first, so a tree that changed since the
// preview — or a destination that sprang into existence — aborts the commit
// before anything is created. The copy is staged in a temporary directory
// next to the destination (same filesystem, so the final rename is atomic)
// and rolled back on any failure; existing destination files are never
// overwritten.
func CommitDirCopy(afs afero.Fs, plan *DirCopyPlan, fileMode, dirMode fs.FileMode) error {
	if plan == nil || len(plan.Entries) == 0 {
		return os.ErrInvalid
	}
	switch {
	case len(plan.Conflicts) > 0:
		return errExists(joinPath(plan.Dest, plan.Conflicts[0]))
	case len(plan.Problems) > 0:
		return fmt.Errorf("%w: %s", ErrCopyNotViable, plan.Problems[0])
	case plan.HasFreeBytes && uint64(plan.TotalBytes) > plan.FreeBytes:
		return fmt.Errorf("%w: need %d bytes, have %d", ErrCopyNoSpace, plan.TotalBytes, plan.FreeBytes)
	}

	// Re-verify the source manifest: nothing may have changed since preview.
	for _, e := range plan.Entries {
		info, err := afs.Stat(joinPath(plan.Source, e.Path))
		if err != nil {
			return fmt.Errorf("%w: %s: %v", ErrCopySourceChanged, e.Path, err)
		}
		if info.IsDir() != e.IsDir {
			return fmt.Errorf("%w: %s: type changed", ErrCopySourceChanged, e.Path)
		}
		if !e.IsDir && (info.Size() != e.Size || !info.ModTime().Equal(e.ModTime)) {
			return fmt.Errorf("%w: %s: content changed", ErrCopySourceChanged, e.Path)
		}
	}

	// Re-verify the target state: nothing may be overwritten.
	for _, e := range plan.Entries {
		if exists, err := existsPath(afs, joinPath(plan.Dest, e.Path)); err != nil {
			return err
		} else if exists {
			return errExists(joinPath(plan.Dest, e.Path))
		}
	}

	// Stage the copy next to the destination and roll it back on failure.
	staging := fmt.Sprintf("%s.fb-copy-%s", plan.Dest, randomSuffix())
	if err := afs.MkdirAll(staging, dirMode); err != nil {
		return err
	}
	committed := false
	defer func() {
		if !committed {
			_ = afs.RemoveAll(staging)
		}
	}()

	for _, e := range plan.Entries {
		target := joinPath(staging, e.Path)
		if e.IsDir {
			if err := afs.MkdirAll(target, e.Mode); err != nil {
				return err
			}
			if err := afs.Chmod(target, e.Mode); err != nil {
				return err
			}
			continue
		}
		if err := copyFileExclusive(afs, joinPath(plan.Source, e.Path), target, fileMode, e.Mode); err != nil {
			return err
		}
	}

	// Final check, then atomically move the staged tree into place.
	if exists, err := existsPath(afs, plan.Dest); err != nil {
		return err
	} else if exists {
		return errExists(plan.Dest)
	}
	if err := afs.Rename(staging, plan.Dest); err != nil {
		return err
	}
	committed = true
	return nil
}

// copyFileExclusive copies one file, refusing to replace an existing
// destination, and applies the source file's mode.
func copyFileExclusive(afs afero.Fs, src, dst string, createMode, srcMode fs.FileMode) error {
	in, err := afs.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()

	out, err := afs.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, createMode)
	if err != nil {
		return err
	}
	_, copyErr := io.Copy(out, in)
	closeErr := out.Close()
	if copyErr != nil {
		return copyErr
	}
	if closeErr != nil {
		return closeErr
	}

	return afs.Chmod(dst, srcMode)
}

// existsPath reports whether name exists, using Lstat where the filesystem
// supports it so a dangling symlink at the destination also counts.
func existsPath(afs afero.Fs, name string) (bool, error) {
	if lst, ok := afs.(afero.Lstater); ok {
		_, _, err := lst.LstatIfPossible(name)
		if err == nil {
			return true, nil
		}
		if os.IsNotExist(err) {
			return false, nil
		}
		return false, err
	}
	return afero.Exists(afs, name)
}

// errExists reports an already-existing destination as a *fs.PathError so
// callers (and os.IsExist) recognize it as a conflict.
func errExists(name string) error {
	return &fs.PathError{Op: "copy", Path: name, Err: fs.ErrExist}
}

func joinPath(base, rel string) string {
	if rel == "" {
		return base
	}
	return base + "/" + rel
}

func randomSuffix() string {
	var b [6]byte
	if _, err := rand.Read(b[:]); err != nil {
		return fmt.Sprintf("%d", time.Now().UnixNano())
	}
	return hex.EncodeToString(b[:])
}
