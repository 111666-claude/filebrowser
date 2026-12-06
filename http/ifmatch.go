package fbhttp

import (
	"net/http"
	"os"
	"strings"
	"sync"

	"github.com/spf13/afero"

	"github.com/filebrowser/filebrowser/v2/files"
)

// conditionalMu serializes conditional (If-Match) mutations. The precondition
// check and the operation it guards must be atomic: without the lock two
// concurrent requests could both observe a matching tag and then both move or
// delete, running their hooks twice and losing one operation's result. Only
// requests carrying an If-Match header pay for the lock; legacy clients keep
// the previous, unlocked behavior.
var conditionalMu sync.Mutex

// lockConditional takes conditionalMu when the request carries an If-Match
// header and returns the unlock function (a no-op otherwise). Callers defer
// it so the lock spans both checkIfMatch and the guarded operation.
func lockConditional(r *http.Request) func() {
	if r.Header.Get("If-Match") == "" {
		return func() {}
	}

	conditionalMu.Lock()
	return conditionalMu.Unlock
}

// checkIfMatch evaluates the request's If-Match header against the current
// state of path. It returns (0, nil) when the operation may proceed: either
// no condition was sent (legacy clients keep the original semantics) or one
// of the listed tags matches. A mismatch yields http.StatusPreconditionFailed
// before any move, delete, write or hook runs.
//
// The current tag is computed with Stat, which follows symbolic links, so the
// comparison always targets the file the operation would actually touch: a
// symlink planted as a path alias cannot smuggle a stale tag past the check,
// because retargeting the link changes the resolved file's identity.
func checkIfMatch(r *http.Request, fsys afero.Fs, path string) (int, error) {
	header := r.Header.Get("If-Match")
	if header == "" {
		return 0, nil
	}

	info, err := fsys.Stat(path)
	if err != nil {
		// A resource that no longer exists cannot match any tag ("*"
		// included), and a precondition failure is the explicit conflict the
		// client needs to distinguish from a plain missing file.
		if os.IsNotExist(err) {
			return http.StatusPreconditionFailed, nil
		}
		return errToStatus(err), err
	}

	current := files.ETag(info)
	for _, tag := range strings.Split(header, ",") {
		tag = strings.TrimSpace(tag)
		// Weak comparison: a move or delete cares about the entity's
		// identity, not byte-range equivalence, so a client-side "W/" prefix
		// is accepted against our strong tag.
		if tag == "*" || strings.TrimPrefix(tag, "W/") == current {
			return 0, nil
		}
	}

	return http.StatusPreconditionFailed, nil
}
