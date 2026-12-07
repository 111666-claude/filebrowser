package duplicates

import (
	"context"
	"crypto/md5"
	"crypto/sha1"
	"crypto/sha256"
	"crypto/sha512"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"io"
	"os"
	"path"
	"sort"
	"strings"

	"github.com/spf13/afero"
)

// errWalkBound stops a recursive walk once a file-count bound is tripped. It
// is an internal control signal, never returned to callers.
var errWalkBound = errors.New("duplicates: walk bound reached")

// Scanner performs bounded duplicate scans against an afero filesystem. In
// File Browser the filesystem is the authenticated user's scoped Fs rooted at
// that user's scope; virtual paths are "/" separated and relative to it.
type Scanner struct {
	Fs afero.Fs
}

// NewScanner creates a Scanner for fsys.
func NewScanner(fsys afero.Fs) *Scanner {
	return &Scanner{Fs: fsys}
}

// scanState accumulates enumeration counters and the size buckets.
type scanState struct {
	fileCount      int
	ruleSkipped    int
	symlinksSkip   int
	otherSkip      int
	oversizeSkip   int
	candidateCount int
	hashedBytes    int64

	buckets map[int64][]*Entry

	budgetSkippedGroups int
	budgetSkippedBytes  int64

	warnings []string
	limits   []Limit
}

// Scan walks opts.Root and returns the duplicate report. The scan is read-only.
// A nil error with a non-nil Report means the scan completed (possibly with
// Limits recording bound truncation); a non-nil error means the scan could not
// be performed or was canceled.
func (s *Scanner) Scan(ctx context.Context, opts Options) (*Report, error) {
	o, err := opts.Normalize()
	if err != nil {
		return nil, err
	}
	if s.Fs == nil {
		return nil, fmt.Errorf("%w: nil filesystem", ErrInvalidOptions)
	}

	root := normalizeRoot(o.Root)

	// The root itself must exist, be a directory and pass the checker.
	rootInfo, err := s.Fs.Stat(root)
	if err != nil {
		return nil, err
	}
	if !rootInfo.IsDir() {
		return nil, fmt.Errorf("%w: root %q is not a directory", ErrInvalidOptions, root)
	}
	if o.Checker != nil && !o.Checker.Check(root) {
		return nil, fmt.Errorf("%w: %s", os.ErrPermission, root)
	}

	st := &scanState{buckets: make(map[int64][]*Entry)}

	if err := s.walk(ctx, root, &o, st); err != nil {
		if errors.Is(err, errWalkBound) {
			// The MaxFiles limit notice was recorded when the bound tripped.
		} else {
			return nil, err
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	groups, err := s.hashAndGroup(ctx, &o, st)
	if err != nil {
		return nil, err
	}

	// Order groups by reclaimable space (most valuable first), then size and
	// digest for a deterministic output.
	sort.Slice(groups, func(i, j int) bool {
		a, b := groups[i], groups[j]
		if a.ReclaimableBytes != b.ReclaimableBytes {
			return a.ReclaimableBytes > b.ReclaimableBytes
		}
		if a.Size != b.Size {
			return a.Size > b.Size
		}
		return a.Digest < b.Digest
	})

	if len(groups) > o.MaxGroups {
		st.limits = append(st.limits, Limit{
			Kind: LimitMaxGroups, Limit: int64(o.MaxGroups), Observed: int64(len(groups)),
			Message: fmt.Sprintf("only the %d groups with the most reclaimable bytes are shown; %d more duplicate groups were truncated", o.MaxGroups, len(groups)-o.MaxGroups),
		})
		groups = groups[:o.MaxGroups]
	}

	if st.oversizeSkip > 0 {
		st.limits = append(st.limits, Limit{
			Kind: LimitMaxFileSize, Limit: o.MaxFileSize, Observed: int64(st.oversizeSkip),
			Message: fmt.Sprintf("%d regular file(s) larger than the %s cap were excluded", st.oversizeSkip, humanBytes(o.MaxFileSize)),
		})
	}
	if st.budgetSkippedGroups > 0 {
		st.limits = append(st.limits, Limit{
			Kind: LimitMaxHashBytes, Limit: o.MaxHashBytes, Observed: st.hashedBytes,
			Message: fmt.Sprintf("%d size group(s) (about %s of potential reads) were skipped because the digest byte budget of %s was exhausted", st.budgetSkippedGroups, humanBytes(st.budgetSkippedBytes), humanBytes(o.MaxHashBytes)),
		})
	}

	report := &Report{
		Root:            root,
		Algorithm:       o.Algorithm,
		Groups:          groups,
		FileCount:       st.fileCount,
		RuleSkipped:     st.ruleSkipped,
		SymlinksSkipped: st.symlinksSkip,
		OtherSkipped:    st.otherSkip,
		OversizeSkipped: st.oversizeSkip,
		CandidateCount:  st.candidateCount,
		HashedBytes:     st.hashedBytes,
		Limits:          st.limits,
		GeneratedAt:     o.Now(),
	}
	for _, g := range groups {
		report.DuplicateFileCount += g.Count
		report.ReclaimableBytes += g.ReclaimableBytes
	}
	if len(st.warnings) > 0 {
		report.Warnings = append([]string(nil), st.warnings...)
	}
	return report, nil
}

// walk recursively enumerates regular files under dir, populating size
// buckets. It never follows symlinks: a symlink is counted and skipped so a
// link inside the root can neither smuggle external content into a group nor
// be mistaken for a regular duplicate.
func (s *Scanner) walk(ctx context.Context, dir string, o *Options, st *scanState) error {
	if err := ctx.Err(); err != nil {
		return err
	}

	infos, err := afero.ReadDir(s.Fs, dir)
	if err != nil {
		// An unreadable directory must not abort the whole bounded scan; the
		// warning is surfaced in the report and its files are simply absent.
		st.warnings = append(st.warnings, fmt.Sprintf("cannot read directory %s: %v", dir, err))
		return nil
	}

	for _, info := range infos {
		if err := ctx.Err(); err != nil {
			return err
		}

		name := info.Name()
		p := path.Join(dir, name)

		// Prefer Lstat so a symlink's own mode is visible even when the Fs
		// would otherwise follow it.
		if li, lerr := lstatIfPossible(s.Fs, p); lerr == nil {
			info = li
		}

		switch {
		case info.IsDir():
			if o.Checker != nil && !o.Checker.Check(p) {
				continue // rules hide the whole subtree
			}
			if err := s.walk(ctx, p, o, st); err != nil {
				return err
			}
		case info.Mode()&os.ModeSymlink != 0:
			st.symlinksSkip++
		case !info.Mode().IsRegular():
			st.otherSkip++
		case o.Checker != nil && !o.Checker.Check(p):
			st.ruleSkipped++
		default:
			st.fileCount++
			if st.fileCount > o.MaxFiles {
				st.limits = append(st.limits, Limit{
					Kind: LimitMaxFiles, Limit: int64(o.MaxFiles), Observed: int64(st.fileCount),
					Message: fmt.Sprintf("scan stopped after %d regular files (MaxFiles=%d); results cover only the prefix of the tree", st.fileCount, o.MaxFiles),
				})
				return errWalkBound
			}
			if info.Size() > o.MaxFileSize {
				st.oversizeSkip++
				continue
			}

			e := &Entry{
				Path:    p,
				Name:    name,
				Dir:     path.Dir(p),
				Size:    info.Size(),
				ModTime: info.ModTime(),
				Mode:    uint32(info.Mode()),
				Snapshot: Snapshot{
					Size:            info.Size(),
					ModTimeUnixNano: info.ModTime().UnixNano(),
					Mode:            uint32(info.Mode()),
				},
			}
			if dev, inode, ok := fileIdentity(info); ok {
				e.Snapshot.Dev = dev
				e.Snapshot.Inode = inode
			}
			st.buckets[info.Size()] = append(st.buckets[info.Size()], e)
		}
	}
	return nil
}

// hashAndGroup digests every size bucket with at least two members that fits
// the byte budget, then builds content groups.
func (s *Scanner) hashAndGroup(ctx context.Context, o *Options, st *scanState) ([]*Group, error) {
	type bucket struct {
		size    int64
		entries []*Entry
	}

	var buckets []bucket
	for size, es := range st.buckets {
		if len(es) >= 2 {
			buckets = append(buckets, bucket{size: size, entries: es})
		}
	}
	// Cheapest-first by total read cost keeps the maximum number of complete
	// groups inside the budget and makes output deterministic.
	sort.Slice(buckets, func(i, j int) bool {
		ci := buckets[i].size * int64(len(buckets[i].entries))
		cj := buckets[j].size * int64(len(buckets[j].entries))
		if ci != cj {
			return ci < cj
		}
		return buckets[i].size < buckets[j].size
	})

	var groups []*Group
	for _, b := range buckets {
		if err := ctx.Err(); err != nil {
			return nil, err
		}

		cost := b.size * int64(len(b.entries))
		if st.hashedBytes+cost > o.MaxHashBytes {
			st.budgetSkippedGroups++
			st.budgetSkippedBytes += cost
			continue
		}

		hashFailed := false
		for _, e := range b.entries {
			digest, n, err := hashFile(ctx, s.Fs, e.Path, o.Algorithm)
			if err != nil {
				if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
					return nil, err
				}
				st.warnings = append(st.warnings, fmt.Sprintf("cannot hash %s: %v", e.Path, err))
				hashFailed = true
				break
			}
			e.Digest = digest
			e.Snapshot.Digest = digest
			st.candidateCount++
			st.hashedBytes += n
		}
		// A bucket with an unreadable member cannot yield a trustworthy group,
		// so the whole bucket is dropped from the report (the warning names
		// the file).
		if hashFailed {
			continue
		}

		byDigest := make(map[string][]*Entry)
		for _, e := range b.entries {
			byDigest[e.Digest] = append(byDigest[e.Digest], e)
		}
		for digest, es := range byDigest {
			if len(es) < 2 {
				continue // same size but different content: not duplicates
			}
			groups = append(groups, buildGroup(digest, b.size, es))
		}
	}
	return groups, nil
}

// buildGroup sorts members and chooses the deterministic keeper suggestion.
func buildGroup(digest string, size int64, es []*Entry) *Group {
	sort.Slice(es, func(i, j int) bool { return es[i].Path < es[j].Path })
	g := &Group{
		ID:               digest,
		Digest:           digest,
		Size:             size,
		Count:            len(es),
		Entries:          es,
		ReclaimableBytes: size * int64(len(es)-1),
	}
	g.SuggestedKeeper = suggestKeeper(es)
	return g
}

// suggestKeeper picks the copy with the shallowest directory depth, then the
// shortest path, then the lexicographically smallest path.
func suggestKeeper(es []*Entry) string {
	best := es[0].Path
	bestDepth := strings.Count(best, "/")
	for _, e := range es[1:] {
		depth := strings.Count(e.Path, "/")
		if depth < bestDepth ||
			(depth == bestDepth && len(e.Path) < len(best)) ||
			(depth == bestDepth && len(e.Path) == len(best) && e.Path < best) {
			best = e.Path
			bestDepth = depth
		}
	}
	return best
}

// ctxReader aborts an in-flight hash read when the context is canceled.
type ctxReader struct {
	r   io.Reader
	ctx context.Context
}

func (c *ctxReader) Read(p []byte) (int, error) {
	if err := c.ctx.Err(); err != nil {
		return 0, err
	}
	n, err := c.r.Read(p)
	if n > 0 {
		if cerr := c.ctx.Err(); cerr != nil {
			return n, cerr
		}
	}
	return n, err
}

// hashFile streams the digest of fsys-relative path using algo. It returns the
// hex digest and the number of bytes hashed.
func hashFile(ctx context.Context, fsys afero.Fs, p, algo string) (string, int64, error) {
	f, err := fsys.Open(p)
	if err != nil {
		return "", 0, err
	}
	defer f.Close()

	h, err := newHash(algo)
	if err != nil {
		return "", 0, err
	}

	n, err := io.Copy(h, &ctxReader{r: f, ctx: ctx})
	if err != nil {
		return "", n, err
	}
	return hex.EncodeToString(h.Sum(nil)), n, nil
}

func newHash(algo string) (hash.Hash, error) {
	switch algo {
	case AlgorithmSHA256:
		return sha256.New(), nil
	case AlgorithmSHA1:
		return sha1.New(), nil
	case AlgorithmMD5:
		return md5.New(), nil
	case AlgorithmSHA512:
		return sha512.New(), nil
	default:
		return nil, &InvalidOptionError{Algorithm: algo}
	}
}

// normalizeRoot canonicalizes a caller-supplied root to a slash-absolute
// virtual path ("" and "/" both become "/").
func normalizeRoot(root string) string {
	if root == "" {
		return "/"
	}
	if !strings.HasPrefix(root, "/") {
		root = "/" + root
	}
	return path.Clean(root)
}

// humanBytes renders a byte count for limit messages (KiB/MiB/GiB).
func humanBytes(n int64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	div, exp := int64(unit), 0
	for v := n / unit; v >= unit; v /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %ciB", float64(n)/float64(div), "KMGTPE"[exp])
}
