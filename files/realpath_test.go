package files

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/spf13/afero"
)

func TestResolveRealPathFollowsAliasesAndMissingTails(t *testing.T) {
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "locked"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(root, "locked"), filepath.Join(root, "alias")); err != nil {
		t.Skipf("cannot create symlink: %v", err)
	}

	fs := NewScopedFs(afero.NewOsFs(), root)

	t.Run("direct path", func(t *testing.T) {
		got, ok := ResolveRealPath(fs, "/locked")
		if !ok || got != filepath.Join(root, "locked") {
			t.Fatalf("ResolveRealPath = %q, %v", got, ok)
		}
	})

	t.Run("alias path resolves to the target", func(t *testing.T) {
		got, ok := ResolveRealPath(fs, "/alias")
		if !ok || got != filepath.Join(root, "locked") {
			t.Fatalf("ResolveRealPath alias = %q, %v", got, ok)
		}
	})

	t.Run("nonexistent tail resolves against its ancestor", func(t *testing.T) {
		got, ok := ResolveRealPath(fs, "/alias/new/file.txt")
		if !ok || got != filepath.Join(root, "locked", "new", "file.txt") {
			t.Fatalf("ResolveRealPath missing tail = %q, %v", got, ok)
		}
	})

	t.Run("SameRealPath sees aliases as the same subtree", func(t *testing.T) {
		a, _ := ResolveRealPath(fs, "/alias/deep")
		b, _ := ResolveRealPath(fs, "/locked")
		same, aInB, bInA := SameRealPath(a, b, false)
		if same || !aInB || bInA {
			t.Fatalf("SameRealPath = same:%v aInB:%v bInA:%v", same, aInB, bInA)
		}
	})
}
