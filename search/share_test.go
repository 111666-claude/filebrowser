package search

import (
	"context"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"testing"

	"github.com/filebrowser/filebrowser/v2/files"
	"github.com/spf13/afero"
)

// buildTwoTreeFixture creates two sibling trees under root: "shared" (the
// search root) and "outside" (the symlink target), plus one escaping
// symlink shared/link-out -> ../outside.
func buildTwoTreeFixture(t *testing.T) (root, shareRoot string) {
	t.Helper()

	root = t.TempDir()
	shareRoot = filepath.Join(root, "shared")
	outside := filepath.Join(root, "outside")

	mustMkdirAll(t, filepath.Join(shareRoot, "reports"))
	mustMkdirAll(t, filepath.Join(outside, "deep"))

	mustWriteFile(t, filepath.Join(shareRoot, "reports", "q1-report.txt"), "q1 report")
	mustWriteFile(t, filepath.Join(shareRoot, "reports", "annual-report.md"), "annual")
	mustWriteFile(t, filepath.Join(shareRoot, "alpha-report.log"), "alpha")
	mustWriteFile(t, filepath.Join(shareRoot, "notes.txt"), "notes")
	mustWriteFile(t, filepath.Join(outside, "secret-report.txt"), "secret")
	mustWriteFile(t, filepath.Join(outside, "outside-readme.txt"), "readme")
	mustWriteFile(t, filepath.Join(outside, "deep", "deep-report.txt"), "deep")

	if err := os.Symlink(filepath.Join("..", "outside"), filepath.Join(shareRoot, "link-out")); err != nil {
		t.Skipf("symlinks are not supported on this platform: %v", err)
	}

	return root, shareRoot
}

func mustMkdirAll(t *testing.T, p string) {
	t.Helper()
	if err := os.MkdirAll(p, 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", p, err)
	}
}

func mustWriteFile(t *testing.T, p, content string) {
	t.Helper()
	if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
		t.Fatalf("write %s: %v", p, err)
	}
}

func hitPaths(report *ShareReport) []string {
	paths := make([]string, 0, len(report.Items))
	for _, item := range report.Items {
		paths = append(paths, item.Path)
	}
	sort.Strings(paths)
	return paths
}

// The core security set: searching the shared tree for "report" returns only
// names inside the share; the out-of-bounds tree and anything reachable via
// the escaping symlink are absent.
func TestSearchShareResultSetExcludesEscapingSymlink(t *testing.T) {
	t.Parallel()

	_, shareRoot := buildTwoTreeFixture(t)
	fsys := files.NewScopedFs(afero.NewOsFs(), shareRoot)

	report, err := SearchShare(context.Background(), fsys, "report", MaxShareSearchDepth, MaxShareSearchResults, nil)
	if err != nil {
		t.Fatalf("SearchShare: %v", err)
	}

	want := []string{
		"alpha-report.log",
		"reports",
		"reports/annual-report.md",
		"reports/q1-report.txt",
	}
	if got := hitPaths(report); !equalStrings(got, want) {
		t.Fatalf("result set mismatch\nwant: %v\ngot:  %v", want, got)
	}
	if report.Count != len(want) {
		t.Errorf("count = %d, want %d", report.Count, len(want))
	}
	if report.Truncated {
		t.Errorf("unexpected truncation")
	}
	for _, p := range hitPaths(report) {
		if strings.Contains(p, "link-out") || strings.Contains(p, "outside") || strings.Contains(p, "secret") {
			t.Errorf("out-of-bounds path leaked into results: %q", p)
		}
	}
}

// The depth cap stops traversal at maxDepth levels below the root.
func TestSearchShareDepthLimit(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	// a1/a2/.../a8/mid-report.txt sits at depth 9 (a1=1 ... a8=8, file=9).
	dir := root
	for i := 1; i <= 8; i++ {
		dir = filepath.Join(dir, "a"+strconv.Itoa(i))
		mustMkdirAll(t, dir)
	}
	mustWriteFile(t, filepath.Join(dir, "mid-report.txt"), "mid")
	// One more level down: a9/deep-report.txt at depth 10.
	mustMkdirAll(t, filepath.Join(dir, "a9"))
	mustWriteFile(t, filepath.Join(dir, "a9", "deep-report.txt"), "deep")
	// Shallow hit at depth 1.
	mustWriteFile(t, filepath.Join(root, "top-report.txt"), "top")

	fsys := files.NewScopedFs(afero.NewOsFs(), root)

	report, err := SearchShare(context.Background(), fsys, "report", 2, MaxShareSearchResults, nil)
	if err != nil {
		t.Fatalf("SearchShare: %v", err)
	}

	got := hitPaths(report)
	// With depth limit 2 only entries at depth <= 2 are visible:
	// top-report.txt (depth 1) and a1 (dir, name "a1" does not match).
	// a1/a2 is a dir at depth 2 (name no match); its contents are depth 3
	// and never traversed.
	if !equalStrings(got, []string{"top-report.txt"}) {
		t.Fatalf("depth-limited set mismatch: %v", got)
	}

	// Raising the cap to 9 surfaces the depth-9 file but not depth-10.
	report, err = SearchShare(context.Background(), fsys, "report", 9, MaxShareSearchResults, nil)
	if err != nil {
		t.Fatalf("SearchShare depth 9: %v", err)
	}
	got = hitPaths(report)
	if !containsPath(got, filepath.ToSlash(filepath.Join("a1", "a2", "a3", "a4", "a5", "a6", "a7", "a8", "mid-report.txt"))) {
		t.Errorf("expected depth-9 hit, got %v", got)
	}
	for _, p := range got {
		if strings.Contains(p, "deep-report") {
			t.Errorf("depth-10 hit must be excluded by cap 9: %v", got)
		}
	}
}

// The hit cap truncates the set and reports Truncated.
func TestSearchShareHitLimit(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	for i := 0; i < 10; i++ {
		mustWriteFile(t, filepath.Join(root, "hit-report-"+strconv.Itoa(i)+".txt"), "x")
	}
	fsys := files.NewScopedFs(afero.NewOsFs(), root)

	report, err := SearchShare(context.Background(), fsys, "report", MaxShareSearchDepth, 3, nil)
	if err != nil {
		t.Fatalf("SearchShare: %v", err)
	}
	if !report.Truncated {
		t.Errorf("expected Truncated=true at hit cap")
	}
	if report.Count != 3 || len(report.Items) != 3 {
		t.Errorf("expected exactly 3 items, count=%d len=%d", report.Count, len(report.Items))
	}
}

// Query syntax from the authenticated search is honored: type:txt filters by
// extension and quoted terms match exactly.
func TestSearchShareQuerySyntax(t *testing.T) {
	t.Parallel()

	_, shareRoot := buildTwoTreeFixture(t)
	fsys := files.NewScopedFs(afero.NewOsFs(), shareRoot)

	report, err := SearchShare(context.Background(), fsys, `type:txt q1`, MaxShareSearchDepth, MaxShareSearchResults, nil)
	if err != nil {
		t.Fatalf("SearchShare type:txt: %v", err)
	}
	if got := hitPaths(report); !equalStrings(got, []string{"reports/q1-report.txt"}) {
		t.Errorf("type:txt + term set mismatch: %v", got)
	}

	report, err = SearchShare(context.Background(), fsys, `"annual-report"`, MaxShareSearchDepth, MaxShareSearchResults, nil)
	if err != nil {
		t.Fatalf("SearchShare quoted: %v", err)
	}
	if got := hitPaths(report); !equalStrings(got, []string{"reports/annual-report.md"}) {
		t.Errorf("quoted term set mismatch: %v", got)
	}
}

func equalStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func containsPath(paths []string, want string) bool {
	for _, p := range paths {
		if p == want {
			return true
		}
	}
	return false
}
