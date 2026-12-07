package duplicates

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/spf13/afero"
)

// ---- test fixtures -------------------------------------------------------

// newTestFS creates a temp on-disk user root and returns its OS path plus an
// afero filesystem rooted at it (mirroring users.User.Fs in production).
func newTestFS(t *testing.T) (string, afero.Fs) {
	t.Helper()
	root := t.TempDir()
	scope := filepath.Join(root, "user")
	if err := os.MkdirAll(scope, 0o755); err != nil {
		t.Fatalf("mkdir scope: %v", err)
	}
	return scope, afero.NewBasePathFs(afero.NewOsFs(), scope)
}

func writeFile(t *testing.T, fsys afero.Fs, virtualPath, content string) {
	t.Helper()
	if dir := path.Dir(virtualPath); dir != "." && dir != "" {
		if err := fsys.MkdirAll(dir, 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", dir, err)
		}
	}
	if err := afero.WriteFile(fsys, virtualPath, []byte(content), 0o644); err != nil {
		t.Fatalf("write %s: %v", virtualPath, err)
	}
}

func readFile(t *testing.T, fsys afero.Fs, virtualPath string) string {
	t.Helper()
	b, err := afero.ReadFile(fsys, virtualPath)
	if err != nil {
		t.Fatalf("read %s: %v", virtualPath, err)
	}
	return string(b)
}

func fileExists(fsys afero.Fs, virtualPath string) bool {
	ok, err := afero.Exists(fsys, virtualPath)
	return err == nil && ok
}

// osPath maps a slash virtual path to the real on-disk path under scope.
func osPath(scope, virtualPath string) string {
	return filepath.Join(scope, filepath.FromSlash(virtualPath))
}

// replaceFileAtomically replaces the file at virtualPath with newContent via a
// temp file + rename, giving the path a fresh inode (a genuine replacement,
// not an in-place write).
func replaceFileAtomically(t *testing.T, scope, virtualPath, newContent string) {
	t.Helper()
	dir := filepath.Dir(osPath(scope, virtualPath))
	tmp, err := os.CreateTemp(dir, ".replace-*")
	if err != nil {
		t.Fatalf("create temp: %v", err)
	}
	tmpName := tmp.Name()
	if _, err := tmp.WriteString(newContent); err != nil {
		t.Fatalf("write temp: %v", err)
	}
	if err := tmp.Close(); err != nil {
		t.Fatalf("close temp: %v", err)
	}
	if err := os.Rename(tmpName, osPath(scope, virtualPath)); err != nil {
		_ = os.Remove(tmpName)
		t.Fatalf("rename replacement: %v", err)
	}
}

func sha256Hex(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

// prefixChecker is a PathChecker that allows everything except paths with the
// given slash prefixes.
type prefixChecker struct {
	denyPrefixes []string
	denyExact    map[string]bool
}

func (c *prefixChecker) Check(p string) bool {
	for _, pre := range c.denyPrefixes {
		if p == pre || startsWithSlashPrefix(p, pre) {
			return false
		}
	}
	if c.denyExact[p] {
		return false
	}
	return true
}

func startsWithSlashPrefix(p, pre string) bool {
	if pre == "/" {
		return true
	}
	return len(p) > len(pre) && p[:len(pre)] == pre && p[len(pre)] == '/'
}

func scanOnce(t *testing.T, fsys afero.Fs, opts Options) *Report {
	t.Helper()
	rep, err := NewScanner(fsys).Scan(context.Background(), opts)
	if err != nil {
		t.Fatalf("scan: %v", err)
	}
	return rep
}

func groupByPath(rep *Report, p string) *Group {
	for _, g := range rep.Groups {
		for _, e := range g.Entries {
			if e.Path == p {
				return g
			}
		}
	}
	return nil
}

func itemFor(result *Result, p string) *ItemResult {
	for _, g := range result.Groups {
		for i := range g.Items {
			if g.Items[i].Path == p {
				return &g.Items[i]
			}
		}
	}
	return nil
}

// ---- required scenario 1: same content, different names ------------------

func TestScanFindsSameContentDifferentNames(t *testing.T) {
	t.Parallel()
	scope, fsys := newTestFS(t)

	const content = "the-same-bytes-regardless-of-the-filename-0123456789"
	writeFile(t, fsys, "/photos/holiday.jpg", content)
	writeFile(t, fsys, "/photos/backup/holiday-copy.jpg", content)
	writeFile(t, fsys, "/archive/holiday (final).jpg", content)
	// Unrelated unique files must not be grouped.
	writeFile(t, fsys, "/docs/unique.txt", "completely different content")
	writeFile(t, fsys, "/docs/notes.txt", "notes only here")
	// Same size as each other but different bytes: size grouping alone must
	// not merge them.
	writeFile(t, fsys, "/docs/same-size-a.bin", "same-length-content-001")
	writeFile(t, fsys, "/docs/same-size-b.bin", "same-length-content-002")

	rep := scanOnce(t, fsys, Options{})

	if len(rep.Groups) != 1 {
		t.Fatalf("expected exactly 1 duplicate group, got %d: %+v", len(rep.Groups), rep.Groups)
	}
	g := rep.Groups[0]
	if g.Digest != sha256Hex(content) {
		t.Errorf("digest = %s, want sha256 of content", g.Digest)
	}
	if g.Size != int64(len(content)) {
		t.Errorf("size = %d, want %d", g.Size, len(content))
	}
	gotPaths := map[string]bool{}
	for _, e := range g.Entries {
		gotPaths[e.Path] = true
		if e.Digest != g.Digest {
			t.Errorf("entry %s digest %s != group %s", e.Path, e.Digest, g.Digest)
		}
		// Identity snapshot must be populated on the Linux test platform.
		if e.Snapshot.Inode == 0 {
			t.Errorf("entry %s has no inode identity snapshot", e.Path)
		}
		if e.Snapshot.Digest != g.Digest {
			t.Errorf("entry %s snapshot digest missing", e.Path)
		}
	}
	for _, want := range []string{
		"/photos/holiday.jpg",
		"/photos/backup/holiday-copy.jpg",
		"/archive/holiday (final).jpg",
	} {
		if !gotPaths[want] {
			t.Errorf("group missing expected path %s; got %v", want, gotPaths)
		}
	}
	if g.Count != 3 {
		t.Errorf("count = %d, want 3", g.Count)
	}
	if want := int64(len(content)) * 2; g.ReclaimableBytes != want {
		t.Errorf("reclaimable = %d, want %d", g.ReclaimableBytes, want)
	}
	if rep.ReclaimableBytes != g.ReclaimableBytes {
		t.Errorf("report reclaimable %d != group %d", rep.ReclaimableBytes, g.ReclaimableBytes)
	}
	// Shallowest+shortest tie-break picks /photos/holiday.jpg.
	if g.SuggestedKeeper != "/photos/holiday.jpg" {
		t.Errorf("suggested keeper = %q, want /photos/holiday.jpg", g.SuggestedKeeper)
	}
	if rep.DuplicateFileCount != 3 {
		t.Errorf("duplicateFileCount = %d, want 3", rep.DuplicateFileCount)
	}
	_ = scope
}

// ---- required scenario 2: same name, different content -------------------

func TestScanDoesNotGroupSameNameDifferentContent(t *testing.T) {
	t.Parallel()
	_, fsys := newTestFS(t)

	// Two files with the identical basename "notes.txt" in different
	// directories, deliberately same length so they collide in the size
	// stage but diverge in the digest stage.
	writeFile(t, fsys, "/dir1/notes.txt", "same-length-content-001")
	writeFile(t, fsys, "/dir2/notes.txt", "same-length-content-002")
	// A genuine duplicate pair elsewhere that the scanner must still find.
	writeFile(t, fsys, "/dir1/secret.dat", "true-duplicate-payload-xyz")
	writeFile(t, fsys, "/dir3/secret-copy.dat", "true-duplicate-payload-xyz")

	rep := scanOnce(t, fsys, Options{})

	if len(rep.Groups) != 1 {
		t.Fatalf("expected only the true duplicate pair, got %d groups: %+v", len(rep.Groups), rep.Groups)
	}
	g := rep.Groups[0]
	if g.Digest != sha256Hex("true-duplicate-payload-xyz") {
		t.Errorf("unexpected group digest %s", g.Digest)
	}
	paths := map[string]bool{}
	for _, e := range g.Entries {
		paths[e.Path] = true
	}
	if !paths["/dir1/secret.dat"] || !paths["/dir3/secret-copy.dat"] {
		t.Errorf("wrong group members: %v", paths)
	}

	// Explicitly assert the two same-named files never share a group.
	for _, grp := range rep.Groups {
		names := map[string]int{}
		for _, e := range grp.Entries {
			names[e.Name]++
		}
		if names["notes.txt"] >= 2 {
			t.Fatalf("same-name different-content files were grouped together: %+v", grp.Entries)
		}
	}
	if groupByPath(rep, "/dir1/notes.txt") != nil || groupByPath(rep, "/dir2/notes.txt") != nil {
		t.Fatal("a same-name different-content file appeared in a duplicate group")
	}
}

// ---- confirmation: keep a specified copy -----------------------------------

func TestConfirmKeepsSpecifiedKeeperAndFreesBytes(t *testing.T) {
	t.Parallel()
	_, fsys := newTestFS(t)

	const content = "keep-one-of-these-three-identical-files!!"
	paths := []string{"/a.txt", "/sub/b.txt", "/sub/deep/c.txt"}
	for _, p := range paths {
		writeFile(t, fsys, p, content)
	}
	rep := scanOnce(t, fsys, Options{})
	if len(rep.Groups) != 1 {
		t.Fatalf("want 1 group, got %d", len(rep.Groups))
	}
	g := rep.Groups[0]

	// The administrator explicitly designates the deepest/oddly-placed copy.
	keeper := "/sub/deep/c.txt"
	res, err := Confirm(context.Background(), fsys, rep, ConfirmOptions{
		Keep: map[string]string{g.ID: keeper},
	})
	if err != nil {
		t.Fatalf("confirm: %v", err)
	}
	if res.DeletedCount != 2 || res.FailedCount != 0 || res.SkippedCount != 0 {
		t.Fatalf("unexpected result: %+v", res)
	}
	if want := int64(len(content)) * 2; res.FreedBytes != want {
		t.Errorf("freed = %d, want %d", res.FreedBytes, want)
	}
	if !fileExists(fsys, keeper) {
		t.Errorf("designated keeper %s was deleted", keeper)
	}
	if got := readFile(t, fsys, keeper); got != content {
		t.Errorf("keeper content = %q, want %q", got, content)
	}
	for _, p := range paths {
		if p == keeper {
			continue
		}
		if fileExists(fsys, p) {
			t.Errorf("non-keeper %s still exists", p)
		}
	}
	for _, p := range paths {
		it := itemFor(res, p)
		if p == keeper {
			if it != nil {
				t.Errorf("keeper %s should not have a deletion item", p)
			}
			continue
		}
		if it == nil || it.Status != StatusDeleted {
			t.Errorf("expected %s deleted item, got %+v", p, it)
		}
	}
}

func TestConfirmDefaultsToSuggestedKeeper(t *testing.T) {
	t.Parallel()
	_, fsys := newTestFS(t)
	const content = "default-keeper-me"
	writeFile(t, fsys, "/zzz.txt", content)
	writeFile(t, fsys, "/aaa.txt", content) // lexicographically shorter-first tie? both depth 1; shorter? equal len? "/aaa.txt" len 8 vs "/zzz.txt" len 8 → lex wins
	rep := scanOnce(t, fsys, Options{})
	g := rep.Groups[0]
	if g.SuggestedKeeper != "/aaa.txt" {
		t.Fatalf("suggested = %q, want /aaa.txt", g.SuggestedKeeper)
	}
	res, err := Confirm(context.Background(), fsys, rep, ConfirmOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if res.DeletedCount != 1 {
		t.Fatalf("deleted=%d want 1: %+v", res.DeletedCount, res.Groups)
	}
	if !fileExists(fsys, "/aaa.txt") || fileExists(fsys, "/zzz.txt") {
		t.Fatalf("default keeper semantics wrong: aaa exists=%v zzz exists=%v", fileExists(fsys, "/aaa.txt"), fileExists(fsys, "/zzz.txt"))
	}
}

// ---- safety: never delete a file replaced after preview -------------------

func TestConfirmSkipsAtomicallyReplacedTarget(t *testing.T) {
	t.Parallel()
	scope, fsys := newTestFS(t)
	const original = "original-duplicate-content"
	writeFile(t, fsys, "/keep.txt", original)
	writeFile(t, fsys, "/victim.txt", original)
	rep := scanOnce(t, fsys, Options{})
	g := rep.Groups[0]

	// Out-of-band concurrent replacement AFTER the preview: a brand-new inode
	// with different content lands at the victim path.
	replaceFileAtomically(t, scope, "/victim.txt", "REPLACED-WITH-DIFFERENT-CONTENT")

	res, err := Confirm(context.Background(), fsys, rep, ConfirmOptions{
		Keep: map[string]string{g.ID: "/keep.txt"},
	})
	if err != nil {
		t.Fatal(err)
	}
	it := itemFor(res, "/victim.txt")
	if it == nil {
		t.Fatal("missing outcome for victim")
	}
	if it.Status != StatusSkipped {
		t.Fatalf("replaced target status = %s (%+v), want skipped", it.Status, it)
	}
	if it.Reason != ReasonIdentityChanged && it.Reason != ReasonDigestChanged {
		t.Errorf("reason = %q, want identity-changed or digest-changed", it.Reason)
	}
	if res.DeletedCount != 0 {
		t.Errorf("expected no deletions, got %+v", res)
	}
	// The replacement must survive untouched with its new content.
	if !fileExists(fsys, "/victim.txt") {
		t.Fatal("replaced file was deleted!")
	}
	if got := readFile(t, fsys, "/victim.txt"); got != "REPLACED-WITH-DIFFERENT-CONTENT" {
		t.Fatalf("replaced content = %q", got)
	}
	if !fileExists(fsys, "/keep.txt") || readFile(t, fsys, "/keep.txt") != original {
		t.Fatal("keeper was damaged")
	}
}

// In-place rewrite keeps the inode but changes bytes (same length so the size
// gate cannot catch it); the digest re-check must.
func TestConfirmSkipsInPlaceRewrittenTarget(t *testing.T) {
	t.Parallel()
	_, fsys := newTestFS(t)
	writeFile(t, fsys, "/keep.txt", "same-length-payload-AAA") // 22 bytes
	writeFile(t, fsys, "/target.txt", "same-length-payload-AAA")
	rep := scanOnce(t, fsys, Options{})
	g := rep.Groups[0]

	// Truncate-and-rewrite through the same path: same inode, same length,
	// different bytes.
	if err := afero.WriteFile(fsys, "/target.txt", []byte("same-length-payload-BBB"), 0o644); err != nil {
		t.Fatal(err)
	}

	res, err := Confirm(context.Background(), fsys, rep, ConfirmOptions{Keep: map[string]string{g.ID: "/keep.txt"}})
	if err != nil {
		t.Fatal(err)
	}
	it := itemFor(res, "/target.txt")
	if it == nil || it.Status != StatusSkipped || it.Reason != ReasonDigestChanged {
		t.Fatalf("want skipped/digest-changed, got %+v (result %+v)", it, res)
	}
	if got := readFile(t, fsys, "/target.txt"); got != "same-length-payload-BBB" {
		t.Fatalf("rewritten file not preserved: %q", got)
	}
}

// If the designated keeper is replaced after preview, the whole group is held.
func TestConfirmBlocksGroupWhenKeeperReplaced(t *testing.T) {
	t.Parallel()
	scope, fsys := newTestFS(t)
	const content = "three-copies-of-the-same-thing"
	writeFile(t, fsys, "/k.txt", content)
	writeFile(t, fsys, "/d1.txt", content)
	writeFile(t, fsys, "/d2.txt", content)
	rep := scanOnce(t, fsys, Options{})
	g := rep.Groups[0]

	replaceFileAtomically(t, scope, "/k.txt", "keeper-was-replaced")

	res, err := Confirm(context.Background(), fsys, rep, ConfirmOptions{Keep: map[string]string{g.ID: "/k.txt"}})
	if err != nil {
		t.Fatal(err)
	}
	gr := res.Groups[0]
	if !gr.Blocked || gr.KeeperVerified {
		t.Fatalf("group should be blocked with unverified keeper: %+v", gr)
	}
	if gr.BlockReason != ReasonKeeperChanged {
		t.Errorf("block reason = %q, want %q", gr.BlockReason, ReasonKeeperChanged)
	}
	if res.DeletedCount != 0 || res.SkippedCount != 2 {
		t.Fatalf("want 0 deleted / 2 skipped, got %+v", res)
	}
	for _, p := range []string{"/k.txt", "/d1.txt", "/d2.txt"} {
		if !fileExists(fsys, p) {
			t.Errorf("%s must still exist after blocked group", p)
		}
	}
}

// ---- required scenario 3: concurrent replacement ------------------------

// TestConcurrentReplacementDuringConfirm injects a replacement at the exact
// point Confirm reaches a target (the BeforeVerify hook), standing in for a
// writer racing the confirmation pass. The racer's file must be caught by
// re-verification and survive; the untouched siblings are deleted.
func TestConcurrentReplacementDuringConfirm(t *testing.T) {
	t.Parallel()
	scope, fsys := newTestFS(t)
	const content = "concurrent-race-duplicate-content"
	writeFile(t, fsys, "/keeper.txt", content)
	targets := []string{"/t1.txt", "/t2.txt", "/t3.txt", "/t4.txt"}
	for _, p := range targets {
		writeFile(t, fsys, p, content)
	}
	rep := scanOnce(t, fsys, Options{})
	g := rep.Groups[0]

	var replacedOnce sync.Once
	opts := ConfirmOptions{
		Keep: map[string]string{g.ID: "/keeper.txt"},
		BeforeVerify: func(_ string, e *Entry) {
			if e.Path != "/t2.txt" {
				return
			}
			replacedOnce.Do(func() {
				// A concurrent process replaces t2 while Confirm is running.
				replaceFileAtomically(t, scope, "/t2.txt", "racing-replacement-bytes")
			})
		},
	}

	res, err := Confirm(context.Background(), fsys, rep, opts)
	if err != nil {
		t.Fatal(err)
	}

	it2 := itemFor(res, "/t2.txt")
	if it2 == nil || it2.Status != StatusSkipped {
		t.Fatalf("racing target t2 should be skipped, got %+v", it2)
	}
	if it2.Reason != ReasonIdentityChanged && it2.Reason != ReasonDigestChanged {
		t.Errorf("t2 reason = %q", it2.Reason)
	}
	if got := readFile(t, fsys, "/t2.txt"); got != "racing-replacement-bytes" {
		t.Fatalf("racing replacement not preserved: %q", got)
	}
	for _, p := range []string{"/t1.txt", "/t3.txt", "/t4.txt"} {
		it := itemFor(res, p)
		if it == nil || it.Status != StatusDeleted {
			t.Errorf("%s should have been deleted, got %+v", p, it)
		}
		if fileExists(fsys, p) {
			t.Errorf("%s still exists", p)
		}
	}
	if !fileExists(fsys, "/keeper.txt") {
		t.Fatal("keeper missing")
	}
}

// TestConcurrentConfirmStress runs many independent preview/confirm cycles
// while a goroutine repeatedly replaces targets. It mainly guards
// race-freedom (run with -race) and confirms the batch always reports
// consistent per-item outcomes and never harms keepers.
func TestConcurrentConfirmStress(t *testing.T) {
	t.Parallel()
	const iterations = 8
	var wg sync.WaitGroup
	for i := 0; i < iterations; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			scope, fsys := newTestFS(t) // t.TempDir is safe from goroutines
			content := "stress-content-" + string(rune('A'+i))
			keeper := "/k.txt"
			writeFile(t, fsys, keeper, content)
			for j := 0; j < 4; j++ {
				writeFile(t, fsys, filepath.Join("/", "d"+string(rune('a'+j))+".txt"), content)
			}
			rep := scanOnce(t, fsys, Options{})
			if len(rep.Groups) != 1 {
				t.Errorf("iter %d: want 1 group", i)
				return
			}
			g := rep.Groups[0]

			stop := make(chan struct{})
			var racer sync.WaitGroup
			racer.Add(1)
			go func() {
				defer racer.Done()
				n := 0
				for {
					select {
					case <-stop:
						return
					default:
					}
					// Atomic rename-over of /da.txt from the racer goroutine.
					target := osPath(scope, "/da.txt")
					tmp, err := os.CreateTemp(filepath.Dir(target), ".race-*")
					if err != nil {
						t.Errorf("racer create temp: %v", err)
						return
					}
					payload := "race-" + time.Now().Format("15:04:05.000000000") + "-" + string(rune('a'+n%26))
					if _, err := tmp.WriteString(payload); err != nil {
						_ = tmp.Close()
						t.Errorf("racer write: %v", err)
						return
					}
					if err := tmp.Close(); err != nil {
						t.Errorf("racer close: %v", err)
						return
					}
					if err := os.Rename(tmp.Name(), target); err != nil {
						_ = os.Remove(tmp.Name())
						t.Errorf("racer rename: %v", err)
						return
					}
					n++
				}
			}()

			res, err := Confirm(context.Background(), fsys, rep, ConfirmOptions{Keep: map[string]string{g.ID: keeper}})
			close(stop)
			racer.Wait()
			if err != nil {
				t.Errorf("iter %d confirm: %v", i, err)
				return
			}
			if res.DeletedCount+res.SkippedCount+res.FailedCount != 4 {
				t.Errorf("iter %d: item counts sum = %d (%+v)", i, res.DeletedCount+res.SkippedCount+res.FailedCount, res)
			}
			if got := readFile(t, fsys, keeper); got != content {
				t.Errorf("iter %d keeper changed: %q", i, got)
			}
			for _, gr := range res.Groups {
				for _, it := range gr.Items {
					if it.Status == StatusDeleted && it.FreedBytes != g.Size {
						t.Errorf("iter %d %s freed %d != size %d", i, it.Path, it.FreedBytes, g.Size)
					}
				}
			}
		}(i)
	}
	wg.Wait()
}

// ---- bounds --------------------------------------------------------------

func TestScanBoundMaxFiles(t *testing.T) {
	t.Parallel()
	_, fsys := newTestFS(t)
	for i := 0; i < 6; i++ {
		writeFile(t, fsys, "/f"+string(rune('0'+i))+".txt", "x")
	}
	rep := scanOnce(t, fsys, Options{MaxFiles: 3})
	if !hasLimit(rep, LimitMaxFiles) {
		t.Errorf("expected max-files limit, got %+v", rep.Limits)
	}
	if rep.FileCount != 4 {
		t.Errorf("FileCount = %d, want 4 (the tripping file is counted)", rep.FileCount)
	}
}

func TestScanBoundMaxFileSize(t *testing.T) {
	t.Parallel()
	_, fsys := newTestFS(t)
	writeFile(t, fsys, "/small-a.txt", "tiny")
	writeFile(t, fsys, "/small-b.txt", "tiny")
	writeFile(t, fsys, "/big.txt", "this-file-is-longer-than-the-cap") // 32 bytes
	rep := scanOnce(t, fsys, Options{MaxFileSize: 10})
	if rep.OversizeSkipped != 1 {
		t.Errorf("OversizeSkipped = %d, want 1", rep.OversizeSkipped)
	}
	if !hasLimit(rep, LimitMaxFileSize) {
		t.Errorf("expected max-file-size limit: %+v", rep.Limits)
	}
	if groupByPath(rep, "/big.txt") != nil {
		t.Error("oversize file must not be grouped")
	}
	if len(rep.Groups) != 1 || rep.Groups[0].Count != 2 {
		t.Errorf("small pair should still group: %+v", rep.Groups)
	}
}

func TestScanBoundMaxHashBytes(t *testing.T) {
	t.Parallel()
	_, fsys := newTestFS(t)
	// Cheap bucket: two 10-byte files -> 20 read bytes.
	writeFile(t, fsys, "/cheap-a.bin", "0123456789")
	writeFile(t, fsys, "/cheap-b.bin", "0123456789")
	// Expensive bucket: two 1000-byte files -> 2000 read bytes.
	big := make([]byte, 1000)
	for i := range big {
		big[i] = byte('A' + i%26)
	}
	writeFile(t, fsys, "/big-a.bin", string(big))
	writeFile(t, fsys, "/big-b.bin", string(big))

	rep := scanOnce(t, fsys, Options{MaxHashBytes: 100})
	if !hasLimit(rep, LimitMaxHashBytes) {
		t.Errorf("expected max-hash-bytes limit: %+v", rep.Limits)
	}
	if len(rep.Groups) != 1 {
		t.Fatalf("expected only the cheap group, got %d", len(rep.Groups))
	}
	g := rep.Groups[0]
	if g.Size != 10 || g.Count != 2 {
		t.Errorf("unexpected group: size=%d count=%d", g.Size, g.Count)
	}
	if groupByPath(rep, "/big-a.bin") != nil {
		t.Error("budget-excluded bucket must not appear as a group")
	}
	if rep.HashedBytes != 20 {
		t.Errorf("HashedBytes = %d, want 20", rep.HashedBytes)
	}

	// Exact-fit budget admits the cheap bucket on a tree that has no
	// expensive bucket to exclude.
	_, fsysExact := newTestFS(t)
	writeFile(t, fsysExact, "/cheap-a.bin", "0123456789")
	writeFile(t, fsysExact, "/cheap-b.bin", "0123456789")
	repExact := scanOnce(t, fsysExact, Options{MaxHashBytes: 20})
	if hasLimit(repExact, LimitMaxHashBytes) {
		t.Errorf("exact-fit budget should not trip: %+v", repExact.Limits)
	}
	if len(repExact.Groups) != 1 || repExact.HashedBytes != 20 {
		t.Errorf("exact-fit: groups=%d hashed=%d", len(repExact.Groups), repExact.HashedBytes)
	}
}

func TestScanBoundMaxGroupsKeepsMostReclaimable(t *testing.T) {
	t.Parallel()
	_, fsys := newTestFS(t)
	// Five pairs with distinct sizes; reclaimable = size (one extra copy).
	for i := 0; i < 5; i++ {
		size := int64(100 * (i + 1))
		payload := make([]byte, size)
		for j := range payload {
			payload[j] = byte('a' + (i*7+j)%26) // distinct per group
		}
		c := string(payload)
		writeFile(t, fsys, "/g"+string(rune('a'+i))+"-1.dat", c)
		writeFile(t, fsys, "/g"+string(rune('a'+i))+"-2.dat", c)
	}
	rep := scanOnce(t, fsys, Options{MaxGroups: 2})
	if !hasLimit(rep, LimitMaxGroups) {
		t.Errorf("expected max-groups limit: %+v", rep.Limits)
	}
	if len(rep.Groups) != 2 {
		t.Fatalf("want 2 groups after cap, got %d", len(rep.Groups))
	}
	// Largest groups are i=4 (500) and i=3 (400).
	if rep.Groups[0].Size != 500 || rep.Groups[1].Size != 400 {
		t.Errorf("groups not ordered by reclaimable desc: sizes %d,%d", rep.Groups[0].Size, rep.Groups[1].Size)
	}
}

func hasLimit(rep *Report, kind string) bool {
	for _, l := range rep.Limits {
		if l.Kind == kind {
			return true
		}
	}
	return false
}

// ---- zero-byte files and symlinks ----------------------------------------

func TestScanZeroByteFilesGrouped(t *testing.T) {
	t.Parallel()
	_, fsys := newTestFS(t)
	writeFile(t, fsys, "/empty1", "")
	writeFile(t, fsys, "/empty2", "")
	rep := scanOnce(t, fsys, Options{})
	if len(rep.Groups) != 1 {
		t.Fatalf("empty files should form one group, got %+v", rep.Groups)
	}
	wantEmptyDigest := sha256Hex("")
	if rep.Groups[0].Digest != wantEmptyDigest {
		t.Errorf("empty digest = %s, want %s", rep.Groups[0].Digest, wantEmptyDigest)
	}
	if rep.Groups[0].ReclaimableBytes != 0 {
		t.Errorf("zero-byte reclaimable = %d", rep.Groups[0].ReclaimableBytes)
	}
}

func TestScanSkipsSymlinks(t *testing.T) {
	t.Parallel()
	scope, fsys := newTestFS(t)
	writeFile(t, fsys, "/real-a.txt", "symlink-target-content")
	writeFile(t, fsys, "/real-b.txt", "symlink-target-content")
	if err := os.Symlink(osPath(scope, "/real-a.txt"), osPath(scope, "/link-to-a.txt")); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	rep := scanOnce(t, fsys, Options{})
	if rep.SymlinksSkipped < 1 {
		t.Errorf("expected symlink counted, report=%+v", rep)
	}
	if groupByPath(rep, "/link-to-a.txt") != nil {
		t.Fatal("symlink must not be a duplicate candidate")
	}
	if len(rep.Groups) != 1 || rep.Groups[0].Count != 2 {
		t.Errorf("regular pair should be the only group: %+v", rep.Groups)
	}
}

// ---- rules / permissions re-verification ---------------------------------

func TestScanCheckerFiltersByRules(t *testing.T) {
	t.Parallel()
	_, fsys := newTestFS(t)
	writeFile(t, fsys, "/secret/a.txt", "secret-dup")
	writeFile(t, fsys, "/secret/b.txt", "secret-dup")
	writeFile(t, fsys, "/public/a.txt", "public-dup")
	writeFile(t, fsys, "/public/b.txt", "public-dup")
	writeFile(t, fsys, "/blocked.txt", "blocked-dup")
	writeFile(t, fsys, "/blocked-copy.txt", "blocked-dup")

	checker := &prefixChecker{
		denyPrefixes: []string{"/secret"},
		denyExact:    map[string]bool{"/blocked.txt": true},
	}
	rep := scanOnce(t, fsys, Options{Checker: checker})
	for _, g := range rep.Groups {
		for _, e := range g.Entries {
			if len(e.Path) >= 7 && e.Path[:7] == "/secret" {
				t.Fatalf("secret path leaked into group: %s", e.Path)
			}
			if e.Path == "/blocked.txt" {
				t.Fatal("rule-denied file must not be grouped")
			}
		}
	}
	if groupByPath(rep, "/public/a.txt") == nil {
		t.Error("public pair should be grouped")
	}
	if rep.RuleSkipped < 1 {
		t.Errorf("expected file-level rule skip counted, got %d", rep.RuleSkipped)
	}
}

func TestConfirmRechecksRulesAndAuthorization(t *testing.T) {
	t.Parallel()
	_, fsys := newTestFS(t)
	writeFile(t, fsys, "/k.txt", "perm-check-content")
	writeFile(t, fsys, "/allowed.txt", "perm-check-content")
	writeFile(t, fsys, "/denied-by-rule.txt", "perm-check-content")
	writeFile(t, fsys, "/denied-by-flag.txt", "perm-check-content")
	rep := scanOnce(t, fsys, Options{})
	g := rep.Groups[0]

	checker := &prefixChecker{denyExact: map[string]bool{"/denied-by-rule.txt": true}}
	res, err := Confirm(context.Background(), fsys, rep, ConfirmOptions{
		Keep:      map[string]string{g.ID: "/k.txt"},
		Checker:   checker,
		CanDelete: func(p string) bool { return p != "/denied-by-flag.txt" },
	})
	if err != nil {
		t.Fatal(err)
	}
	cases := map[string]string{
		"/allowed.txt":        StatusDeleted,
		"/denied-by-rule.txt": StatusSkipped,
		"/denied-by-flag.txt": StatusSkipped,
	}
	for p, wantStatus := range cases {
		it := itemFor(res, p)
		if it == nil {
			t.Errorf("no outcome for %s", p)
			continue
		}
		if it.Status != wantStatus {
			t.Errorf("%s status = %s, want %s (%+v)", p, it.Status, wantStatus, it)
		}
	}
	if it := itemFor(res, "/denied-by-rule.txt"); it != nil && it.Reason != ReasonRuleDenied {
		t.Errorf("rule denial reason = %q", it.Reason)
	}
	if it := itemFor(res, "/denied-by-flag.txt"); it != nil && it.Reason != ReasonNotAuthorized {
		t.Errorf("auth denial reason = %q", it.Reason)
	}
	if !fileExists(fsys, "/denied-by-rule.txt") || !fileExists(fsys, "/denied-by-flag.txt") {
		t.Error("refused items must remain on disk")
	}
	if fileExists(fsys, "/allowed.txt") {
		t.Error("authorized target should have been deleted")
	}
}

// denyRemoveFs wraps an afero.Fs and forces Remove to fail for selected
// virtual paths, simulating an OS permission/IO failure deterministically.
type denyRemoveFs struct {
	afero.Fs
	deny map[string]bool
}

func (d *denyRemoveFs) Remove(name string) error {
	if d.deny[name] {
		return &fs.PathError{Op: "remove", Path: name, Err: fs.ErrPermission}
	}
	return d.Fs.Remove(name)
}

func TestConfirmPartialFailureReportsUndeleted(t *testing.T) {
	t.Parallel()
	_, base := newTestFS(t)
	writeFile(t, base, "/k.txt", "partial-failure-content")
	writeFile(t, base, "/b.txt", "partial-failure-content")
	writeFile(t, base, "/c.txt", "partial-failure-content")
	rep := scanOnce(t, base, Options{})
	g := rep.Groups[0]

	deny := &denyRemoveFs{Fs: base, deny: map[string]bool{"/b.txt": true}}
	res, err := Confirm(context.Background(), deny, rep, ConfirmOptions{Keep: map[string]string{g.ID: "/k.txt"}})
	if err != nil {
		t.Fatal(err)
	}
	if res.DeletedCount != 1 || res.FailedCount != 1 || res.SkippedCount != 0 {
		t.Fatalf("counts wrong: %+v", res)
	}
	itB := itemFor(res, "/b.txt")
	if itB == nil || itB.Status != StatusFailed || itB.Reason != ReasonDeleteFailed {
		t.Fatalf("b should be failed delete-failed: %+v", itB)
	}
	if itB.Error == "" {
		t.Error("failed item should carry the underlying error text")
	}
	itC := itemFor(res, "/c.txt")
	if itC == nil || itC.Status != StatusDeleted {
		t.Errorf("c should be deleted despite b's failure: %+v", itC)
	}
	// The undeleted item is still on disk with its content.
	if !fileExists(base, "/b.txt") {
		t.Error("failed-delete file /b.txt must still exist")
	}
	if got := readFile(t, base, "/b.txt"); got != "partial-failure-content" {
		t.Errorf("b content changed: %q", got)
	}
	if fileExists(base, "/c.txt") {
		t.Error("/c.txt should have been removed")
	}
	if !fileExists(base, "/k.txt") {
		t.Error("keeper missing")
	}
}

// Real filesystem permission check: a read-only parent directory makes unlink
// fail with EACCES for an unprivileged test user. Skipped when running as
// root, for whom directory write bits do not gate unlink.
func TestConfirmReadOnlyParentPermissionFailure(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root bypasses directory permission bits")
	}
	t.Parallel()
	scope, fsys := newTestFS(t)
	roDir := "/readonly"
	if err := fsys.MkdirAll(roDir, 0o755); err != nil {
		t.Fatal(err)
	}
	// Create the victim while the directory is still writable, then lock the
	// directory down: unlinking its entry now requires directory write.
	writeFile(t, fsys, roDir+"/dup.txt", "ro-dir-content")
	if err := os.Chmod(osPath(scope, roDir), 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(osPath(scope, roDir), 0o755) })
	writeFile(t, fsys, "/k.txt", "ro-dir-content")
	writeFile(t, fsys, "/outside-dup.txt", "ro-dir-content")
	rep := scanOnce(t, fsys, Options{})
	g := rep.Groups[0]
	if g == nil || g.Count != 3 {
		t.Fatalf("want 3-member group, got %+v", rep.Groups)
	}

	// Keep the root-level copy; the readonly-dir copy cannot be unlinked.
	res, err := Confirm(context.Background(), fsys, rep, ConfirmOptions{Keep: map[string]string{g.ID: "/k.txt"}})
	if err != nil {
		t.Fatal(err)
	}
	it := itemFor(res, roDir+"/dup.txt")
	if it == nil || it.Status != StatusFailed {
		t.Fatalf("readonly target should fail deletion, got %+v (res=%+v)", it, res)
	}
	if !fileExists(fsys, roDir+"/dup.txt") {
		t.Error("permission-denied file must remain")
	}
	if it2 := itemFor(res, "/outside-dup.txt"); it2 == nil || it2.Status != StatusDeleted {
		t.Errorf("writable sibling should still be deleted: %+v", it2)
	}
}

// ---- plan store ----------------------------------------------------------

func TestPlanStorePutGetExpiryAndEviction(t *testing.T) {
	t.Parallel()
	base := time.Unix(1_700_000_000, 0)
	cur := base
	store := NewPlanStoreWithLimits(time.Minute, 2, func() time.Time { return cur })

	r1 := &Report{Root: "/"}
	id1 := store.Put(r1)
	if got, err := store.Get(id1); err != nil || got != r1 {
		t.Fatalf("get id1: %v %v", got, err)
	}
	if _, err := store.Get("does-not-exist"); !errors.Is(err, ErrPlanNotFound) {
		t.Fatalf("unknown id err = %v, want ErrPlanNotFound", err)
	}

	cur = base.Add(2 * time.Minute)
	if _, err := store.Get(id1); !errors.Is(err, ErrPlanExpired) {
		t.Fatalf("expired id err = %v, want ErrPlanExpired", err)
	}
	if store.Len() != 0 {
		t.Errorf("expired plan should be lazily removed, len=%d", store.Len())
	}

	// Bound eviction with strictly increasing timestamps: max 2 plans.
	cur = base
	a := store.Put(&Report{Root: "a"})
	cur = cur.Add(time.Second)
	b := store.Put(&Report{Root: "b"})
	cur = cur.Add(time.Second)
	c := store.Put(&Report{Root: "c"})
	if store.Len() != 2 {
		t.Fatalf("store len = %d, want 2 (oldest evicted)", store.Len())
	}
	if _, err := store.Get(a); !errors.Is(err, ErrPlanNotFound) {
		t.Errorf("oldest plan %s should have been evicted: %v", a, err)
	}
	if _, err := store.Get(b); err != nil {
		t.Errorf("middle plan should survive: %v", err)
	}
	if _, err := store.Get(c); err != nil {
		t.Errorf("newest plan should survive: %v", err)
	}
	store.Delete(c)
	if _, err := store.Get(c); !errors.Is(err, ErrPlanNotFound) {
		t.Errorf("deleted plan should be gone: %v", err)
	}
}

// ---- validation / serialization ------------------------------------------

func TestConfirmValidatesPlanAndKeeper(t *testing.T) {
	t.Parallel()
	_, fsys := newTestFS(t)
	if _, err := Confirm(context.Background(), fsys, nil, ConfirmOptions{}); !errors.Is(err, ErrInvalidPlan) {
		t.Errorf("nil report err = %v", err)
	}
	writeFile(t, fsys, "/a", "x")
	writeFile(t, fsys, "/b", "x")
	rep := scanOnce(t, fsys, Options{})
	g := rep.Groups[0]
	_, err := Confirm(context.Background(), fsys, rep, ConfirmOptions{Keep: map[string]string{g.ID: "/not-a-member"}})
	if !errors.Is(err, ErrInvalidPlan) {
		t.Errorf("bad keeper err = %v, want ErrInvalidPlan", err)
	}
}

func TestReportJSONRoundTripCarriesSnapshots(t *testing.T) {
	t.Parallel()
	_, fsys := newTestFS(t)
	writeFile(t, fsys, "/a.txt", "json-roundtrip-content")
	writeFile(t, fsys, "/b.txt", "json-roundtrip-content")
	rep := scanOnce(t, fsys, Options{})
	data, err := json.Marshal(rep)
	if err != nil {
		t.Fatal(err)
	}
	var back Report
	if err := json.Unmarshal(data, &back); err != nil {
		t.Fatal(err)
	}
	if len(back.Groups) != 1 || len(back.Groups[0].Entries) != 2 {
		t.Fatalf("round-trip lost groups: %+v", back.Groups)
	}
	if back.Groups[0].Entries[0].Snapshot.Inode == 0 {
		t.Error("snapshot identity did not survive JSON round trip")
	}
	// The echoed report must still confirm safely.
	res, err := Confirm(context.Background(), fsys, &back, ConfirmOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if res.DeletedCount != 1 {
		t.Errorf("post-roundtrip confirm deleted=%d: %+v", res.DeletedCount, res)
	}
}
