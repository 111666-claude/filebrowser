package duplicates

import (
	"os"

	"github.com/spf13/afero"
)

// lstatIfPossible returns the Lstat info for p when fsys implements
// afero.Lstater (the production ScopedFs and BasePathFs do), and falls back to
// a plain Stat otherwise. The boolean reported by LstatIfPossible is not
// needed here: callers only care whether the returned info is a symlink.
func lstatIfPossible(fsys afero.Fs, p string) (os.FileInfo, error) {
	if lstater, ok := fsys.(afero.Lstater); ok {
		info, _, err := lstater.LstatIfPossible(p)
		return info, err
	}
	return fsys.Stat(p)
}
