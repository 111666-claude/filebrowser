package fileutils

import (
	"errors"
	"os"
	"path"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"

	"github.com/filebrowser/filebrowser/v2/files"
	"github.com/spf13/afero"
)

func writeDirCopyFixtures(t *testing.T, afs afero.Fs, fixtures map[string]string) {
	t.Helper()
	names := make([]string, 0, len(fixtures))
	for name := range fixtures {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		if err := afs.MkdirAll(path.Dir(name), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := afero.WriteFile(afs, name, []byte(fixtures[name]), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

// readTree snapshots every file (path → content) and directory (path + "/")
// under root, so tests can compare whole trees before and after an operation.
func readTree(t *testing.T, afs afero.Fs, root string) map[string]string {
	t.Helper()
	tree := map[string]string{}
	err := afero.Walk(afs, root, func(p string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		rel := strings.TrimPrefix(strings.TrimPrefix(p, root), "/")
		if info.IsDir() {
			tree[rel+"/"] = ""
			return nil
		}
		data, err := afero.ReadFile(afs, p)
		if err != nil {
			return err
		}
		tree[rel] = string(data)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return tree
}

// stagingLeftovers lists entries of dir that look like commit staging dirs.
func stagingLeftovers(t *testing.T, afs afero.Fs, dir string) []string {
	t.Helper()
	entries, err := afero.ReadDir(afs, dir)
	if err != nil {
		t.Fatal(err)
	}
	var leftovers []string
	for _, e := range entries {
		if strings.Contains(e.Name(), ".fb-copy-") {
			leftovers = append(leftovers, e.Name())
		}
	}
	return leftovers
}

// A three-file directory copy: the preview must be clean and the commit must
// reproduce the tree at the destination while leaving the source untouched.
func TestDirCopyPreviewAndCommitThreeFiles(t *testing.T) {
	afs := afero.NewMemMapFs()
	writeDirCopyFixtures(t, afs, map[string]string{
		"/src/a.txt":     "alpha",
		"/src/b.txt":     "beta",
		"/src/sub/c.txt": "gamma",
	})
	before := readTree(t, afs, "/src")

	plan, err := PreviewDirCopy(afs, "/src", "/dst", nil)
	if err != nil {
		t.Fatal(err)
	}
	if !plan.OK() {
		t.Fatalf("plan not OK: conflicts=%v problems=%v", plan.Conflicts, plan.Problems)
	}
	if want := int64(len("alpha") + len("beta") + len("gamma")); plan.TotalBytes != want {
		t.Fatalf("TotalBytes = %d, want %d", plan.TotalBytes, want)
	}

	if err := CommitDirCopy(afs, plan, 0o644, 0o755); err != nil {
		t.Fatal(err)
	}

	want := map[string]string{
		"/":         "",
		"sub/":      "",
		"a.txt":     "alpha",
		"b.txt":     "beta",
		"sub/c.txt": "gamma",
	}
	if got := readTree(t, afs, "/dst"); !reflect.DeepEqual(got, want) {
		t.Fatalf("destination tree mismatch:\n got: %v\nwant: %v", got, want)
	}
	if after := readTree(t, afs, "/src"); !reflect.DeepEqual(before, after) {
		t.Fatalf("source tree changed:\nbefore: %v\nafter:  %v", before, after)
	}
	if leftovers := stagingLeftovers(t, afs, "/"); len(leftovers) > 0 {
		t.Fatalf("staging directories left behind: %v", leftovers)
	}
}

// A destination that already exists must show up in the preview, block the
// commit, and keep its pre-existing content.
func TestDirCopyCommitRejectsTargetConflict(t *testing.T) {
	afs := afero.NewMemMapFs()
	writeDirCopyFixtures(t, afs, map[string]string{
		"/src/a.txt":    "alpha",
		"/dst/keep.txt": "keep",
	})

	plan, err := PreviewDirCopy(afs, "/src", "/dst", nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(plan.Conflicts) == 0 {
		t.Fatal("preview did not report the existing destination as a conflict")
	}
	if plan.OK() {
		t.Fatal("plan with conflicts must not be OK")
	}

	err = CommitDirCopy(afs, plan, 0o644, 0o755)
	if err == nil {
		t.Fatal("expected commit to fail on conflict")
	}
	if !os.IsExist(err) {
		t.Fatalf("expected an exist-error, got %v", err)
	}

	data, readErr := afero.ReadFile(afs, "/dst/keep.txt")
	if readErr != nil || string(data) != "keep" {
		t.Fatalf("pre-existing destination file was touched: data=%q err=%v", data, readErr)
	}
	if exists, _ := afero.Exists(afs, "/dst/a.txt"); exists {
		t.Fatal("partial copy landed next to the conflicting destination")
	}
}

// A conflict that appears only after the preview (TOCTOU) must be caught by
// the commit's target re-verification, before anything is created.
func TestDirCopyCommitRechecksTargetState(t *testing.T) {
	afs := afero.NewMemMapFs()
	writeDirCopyFixtures(t, afs, map[string]string{"/src/a.txt": "alpha"})

	plan, err := PreviewDirCopy(afs, "/src", "/dst", nil)
	if err != nil {
		t.Fatal(err)
	}
	if !plan.OK() {
		t.Fatalf("plan not OK: %+v", plan)
	}

	// The destination springs into existence between preview and commit.
	writeDirCopyFixtures(t, afs, map[string]string{"/dst/a.txt": "pre-existing"})

	err = CommitDirCopy(afs, plan, 0o644, 0o755)
	if err == nil {
		t.Fatal("expected commit to fail when the destination appeared after the preview")
	}
	if !os.IsExist(err) {
		t.Fatalf("expected an exist-error, got %v", err)
	}

	data, _ := afero.ReadFile(afs, "/dst/a.txt")
	if string(data) != "pre-existing" {
		t.Fatalf("destination was overwritten: %q", data)
	}
	if leftovers := stagingLeftovers(t, afs, "/"); len(leftovers) > 0 {
		t.Fatalf("staging directories left behind: %v", leftovers)
	}
}

// A source file that changes between preview and commit must abort the
// commit before anything is created.
func TestDirCopyCommitRevalidatesSourceManifest(t *testing.T) {
	afs := afero.NewMemMapFs()
	writeDirCopyFixtures(t, afs, map[string]string{"/src/a.txt": "alpha"})

	plan, err := PreviewDirCopy(afs, "/src", "/dst", nil)
	if err != nil {
		t.Fatal(err)
	}

	if err := afero.WriteFile(afs, "/src/a.txt", []byte("alpha-changed"), 0o644); err != nil {
		t.Fatal(err)
	}

	err = CommitDirCopy(afs, plan, 0o644, 0o755)
	if !errors.Is(err, ErrCopySourceChanged) {
		t.Fatalf("expected ErrCopySourceChanged, got %v", err)
	}
	if exists, _ := afero.Exists(afs, "/dst"); exists {
		t.Fatal("destination was created even though the source changed")
	}
	if leftovers := stagingLeftovers(t, afs, "/"); len(leftovers) > 0 {
		t.Fatalf("staging directories left behind: %v", leftovers)
	}
}

// failNthCreateFs fails the n-th file-creation OpenFile call, simulating a
// write error part-way through a commit.
type failNthCreateFs struct {
	afero.Fs
	failAt int
	count  int
}

func (f *failNthCreateFs) OpenFile(name string, flag int, perm os.FileMode) (afero.File, error) {
	if flag&os.O_CREATE != 0 {
		f.count++
		if f.count == f.failAt {
			return nil, errors.New("injected write failure")
		}
	}
	return f.Fs.OpenFile(name, flag, perm)
}

// When the second file write fails, the commit must roll back everything it
// created: no destination, no staging leftovers, source untouched.
func TestDirCopyCommitRollsBackOnSecondWriteFailure(t *testing.T) {
	mem := afero.NewMemMapFs()
	writeDirCopyFixtures(t, mem, map[string]string{
		"/src/a.txt":     "alpha",
		"/src/b.txt":     "beta",
		"/src/sub/c.txt": "gamma",
	})
	before := readTree(t, mem, "/src")

	afs := &failNthCreateFs{Fs: mem, failAt: 2}

	plan, err := PreviewDirCopy(afs, "/src", "/dst", nil)
	if err != nil {
		t.Fatal(err)
	}
	if !plan.OK() {
		t.Fatalf("plan not OK: %+v", plan)
	}

	err = CommitDirCopy(afs, plan, 0o644, 0o755)
	if err == nil {
		t.Fatal("expected commit to fail on the injected write error")
	}

	if exists, _ := afero.Exists(mem, "/dst"); exists {
		t.Fatal("destination exists after a rolled-back commit")
	}
	if leftovers := stagingLeftovers(t, mem, "/"); len(leftovers) > 0 {
		t.Fatalf("staging directories left behind: %v", leftovers)
	}
	if after := readTree(t, mem, "/src"); !reflect.DeepEqual(before, after) {
		t.Fatalf("source tree changed:\nbefore: %v\nafter:  %v", before, after)
	}
}

// A symlink whose target escapes the user's scope must be reported in the
// preview and must block the commit — never be dereferenced into the copy.
func TestDirCopyPreviewRejectsEscapingSymlink(t *testing.T) {
	base := t.TempDir()
	scope := filepath.Join(base, "scope")
	if err := os.MkdirAll(filepath.Join(scope, "src"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(scope, "src", "ok.txt"), []byte("in-scope"), 0o644); err != nil {
		t.Fatal(err)
	}
	secret := filepath.Join(base, "secret.txt")
	if err := os.WriteFile(secret, []byte("OUT-OF-SCOPE-SECRET"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(secret, filepath.Join(scope, "src", "link.txt")); err != nil {
		t.Skipf("cannot create symlink: %v", err)
	}

	afs := files.NewScopedFs(afero.NewOsFs(), scope)

	plan, err := PreviewDirCopy(afs, "/src", "/dst", nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(plan.Problems) == 0 {
		t.Fatal("preview did not report the escaping symlink as a problem")
	}
	if plan.OK() {
		t.Fatal("plan with problems must not be OK")
	}

	if err := CommitDirCopy(afs, plan, 0o644, 0o755); !errors.Is(err, ErrCopyNotViable) {
		t.Fatalf("expected ErrCopyNotViable, got %v", err)
	}
	if exists, _ := afero.Exists(afs, "/dst"); exists {
		t.Fatal("destination exists after a refused commit")
	}
	if leftovers := stagingLeftovers(t, afs, "/"); len(leftovers) > 0 {
		t.Fatalf("staging directories left behind: %v", leftovers)
	}
}

// An in-scope symlink to a file is legitimate and must be copied
// (dereferenced) by the new commit path, mirroring the legacy behavior.
func TestDirCopyCommitCopiesInScopeSymlink(t *testing.T) {
	scope := t.TempDir()
	if err := os.MkdirAll(filepath.Join(scope, "src"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(scope, "src", "real.txt"), []byte("in-scope"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(scope, "src", "real.txt"), filepath.Join(scope, "src", "link.txt")); err != nil {
		t.Skipf("cannot create symlink: %v", err)
	}

	afs := files.NewScopedFs(afero.NewOsFs(), scope)

	plan, err := PreviewDirCopy(afs, "/src", "/dst", nil)
	if err != nil {
		t.Fatal(err)
	}
	if !plan.OK() {
		t.Fatalf("plan not OK: conflicts=%v problems=%v", plan.Conflicts, plan.Problems)
	}
	if err := CommitDirCopy(afs, plan, 0o644, 0o755); err != nil {
		t.Fatal(err)
	}

	data, err := afero.ReadFile(afs, "/dst/link.txt")
	if err != nil {
		t.Fatalf("expected in-scope symlink to be copied, got: %v", err)
	}
	if string(data) != "in-scope" {
		t.Fatalf("unexpected copied content: %q", data)
	}
}
