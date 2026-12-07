package search

import (
	"context"
	"errors"
	"os"
	"path"
	"strings"
	"time"

	"github.com/spf13/afero"

	"github.com/filebrowser/filebrowser/v2/rules"
)

const (
	// MaxShareSearchDepth bounds how many directory levels below the share
	// root a share search traverses. The share root itself is depth 0 and
	// its immediate entries are depth 1.
	MaxShareSearchDepth = 8

	// MaxShareSearchResults bounds the number of hits returned by a single
	// share search request.
	MaxShareSearchResults = 200

	// MaxShareSearchScanned bounds the total number of directory entries the
	// walker inspects (matches or not). Together with the depth and hit caps
	// it keeps a password-gated public search cheap even inside a very large
	// shared tree.
	MaxShareSearchScanned = 20000
)

// ShareHit is one search result. Path is relative to the share root, uses
// forward slashes and never has a leading "/".
type ShareHit struct {
	Path     string    `json:"path"`
	Name     string    `json:"name"`
	Dir      bool      `json:"dir"`
	Symlink  bool      `json:"isSymlink,omitempty"`
	Size     int64     `json:"size"`
	Modified time.Time `json:"modified"`
}

// ShareReport is the bounded result set of a directory-share search.
type ShareReport struct {
	Query      string     `json:"query"`
	Count      int        `json:"count"`
	Truncated  bool       `json:"truncated"`
	DepthLimit int        `json:"depthLimit"`
	HitLimit   int        `json:"hitLimit"`
	Items      []ShareHit `json:"items"`
}

// errShareLimit unwinds the walk once any bound (hit count or scanned
// entries) is reached. It is never returned to callers: SearchShare converts
// it into ShareReport.Truncated.
var errShareLimit = errors.New("share search bound reached")

// SearchShare performs a bounded, read-only name search inside fsys. The
// filesystem must already be rooted at the share root and symlink-confined
// (the HTTP layer builds it with files.NewScopedFs rebased onto the share
// path). Paths handed to checker are "/"-rooted relative to that root so a
// checker carrying the owner-scope prefix can map them back, exactly as for
// share browsing.
//
// The walker is depth- and hit-bounded, visits entries in lexical order, and
// never descends through symbolic links. A symlink whose target cannot be
// resolved inside the root is skipped entirely (the confinement filesystem
// rejects the Stat with os.ErrPermission), so an out-of-bounds link can
// neither leak its target's names nor be traversed.
func SearchShare(ctx context.Context, fsys afero.Fs, query string, maxDepth, maxResults int, checker rules.Checker) (*ShareReport, error) {
	if maxDepth <= 0 {
		maxDepth = MaxShareSearchDepth
	}
	if maxResults <= 0 {
		maxResults = MaxShareSearchResults
	}

	opts := parseSearch(query)
	report := &ShareReport{
		Query:      query,
		DepthLimit: maxDepth,
		HitLimit:   maxResults,
		Items:      make([]ShareHit, 0),
	}

	var walkErr error
	scanned := 0
	var walk func(dir string, depth int)
	walk = func(dir string, depth int) {
		if walkErr != nil {
			return
		}
		if err := ctx.Err(); err != nil {
			walkErr = err
			return
		}

		entries, err := afero.ReadDir(fsys, dir)
		if err != nil {
			walkErr = err
			return
		}

		for _, info := range entries {
			if len(report.Items) >= maxResults {
				walkErr = errShareLimit
				return
			}
			scanned++
			if scanned > MaxShareSearchScanned {
				walkErr = errShareLimit
				return
			}

			// depth is the depth of dir itself (root = 0), so this entry
			// sits at depth+1. The recursion guard below ensures entries
			// deeper than maxDepth are never reached.
			childDepth := depth + 1

			name := info.Name()
			// path.Join keeps the virtual path clean and "/"-rooted.
			entryPath := path.Join(dir, name)
			relPath := strings.TrimPrefix(entryPath, "/")

			isSymlink := info.Mode()&os.ModeSymlink != 0
			isDir := info.IsDir()

			if isSymlink {
				// Stat dereferences the link through the confinement-aware FS.
				// An escaping link is rejected with os.ErrPermission; a broken
				// link or any other failure means the entry is not accessible
				// and must not be indexed.
				targetInfo, statErr := fsys.Stat(entryPath)
				if statErr != nil {
					continue
				}
				isDir = targetInfo.IsDir()
				// Symbolic links are never descended: this prevents loops and
				// duplicate hits through an in-tree link, while the link's real
				// target files are still visited via their lexical paths.
			}

			// Apply the same access rules and dotfile hiding as share listing.
			if checker != nil && !checker.Check(entryPath) {
				// Denied directories are pruned: rule matching is path-prefix
				// based, so nothing below them could be allowed either.
				continue
			}

			if opts.matches(entryPath) {
				report.Items = append(report.Items, ShareHit{
					Path:     relPath,
					Name:     name,
					Dir:      isDir,
					Symlink:  isSymlink,
					Size:     info.Size(),
					Modified: info.ModTime(),
				})
			}

			// Recurse only into real directories at a depth that still has
			// children within the cap.
			if !isSymlink && isDir && childDepth < maxDepth {
				walk(entryPath, childDepth)
				if walkErr != nil {
					return
				}
			}
		}
	}

	walk("/", 0)

	if errors.Is(walkErr, errShareLimit) {
		report.Truncated = true
		walkErr = nil
	}
	if walkErr != nil {
		return report, walkErr
	}

	report.Count = len(report.Items)
	return report, nil
}
