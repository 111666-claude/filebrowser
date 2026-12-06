package fbhttp

import (
	"log"
	"net/http"
	gopath "path"
	"strconv"

	"github.com/tomasen/realip"

	fberrors "github.com/filebrowser/filebrowser/v2/errors"
	"github.com/filebrowser/filebrowser/v2/rules"
	"github.com/filebrowser/filebrowser/v2/runner"
	"github.com/filebrowser/filebrowser/v2/settings"
	"github.com/filebrowser/filebrowser/v2/storage"
	"github.com/filebrowser/filebrowser/v2/users"
)

type handleFunc func(w http.ResponseWriter, r *http.Request, d *data) (int, error)

type data struct {
	*runner.Runner
	settings *settings.Settings
	server   *settings.Server
	store    *storage.Storage
	user     *users.User
	raw      interface{}

	// checkerPrefix is prepended to every path before evaluating rules. It is
	// set when the user's filesystem has been rebased onto a subdirectory (as
	// done for public shares), so that rules — which are relative to the user's
	// original scope — are still matched against the real path instead of the
	// rebased one. Empty for regular requests.
	checkerPrefix string
}

// Check implements rules.Checker.
func (d *data) Check(path string) bool {
	// Rules are written as "/"-separated virtual paths, but callers hand us
	// paths built by the OS as well as ones taken from the request: afero.Walk
	// and filepath.Join use "\" on Windows, where the filesystem also treats it
	// as a separator. Canonicalize first so the authorization decision does not
	// depend on which separator the caller happened to use.
	path = slashClean(path)

	// When the filesystem has been rebased (e.g. a public share rooted at a
	// subdirectory), the incoming path is relative to that root. Resolve it
	// back to the user's original scope before matching rules, otherwise rules
	// targeting paths below the share root would be silently bypassed.
	if d.checkerPrefix != "" {
		path = gopath.Join(d.checkerPrefix, path)
	}

	if d.user.HideDotfiles && rules.MatchHidden(path) {
		return false
	}

	allow := true
	for _, rule := range d.settings.Rules {
		if rule.Matches(path, d.server.CaseInsensitiveFs) {
			allow = rule.Allow
		}
	}

	for _, rule := range d.user.Rules {
		if rule.Matches(path, d.server.CaseInsensitiveFs) {
			allow = rule.Allow
		}
	}

	return allow
}

// retentionLocked reports whether mutating path would touch a directory that
// a user's retention lock protects.
//
// Two routes are considered. The virtual path supplied by the request is
// resolved back to the user's scope when the filesystem has been rebased
// (public shares), and the path's real on-disk target is compared with each
// lock's real target, because the same bytes can be reached through a symlink,
// a differently spelled in-scope path, or an alias rooted below the lock.
//
// inside covers any descendant, and ancestor covers the directory containing a
// locked subtree: deleting or moving an ancestor would remove the protected
// bytes just as surely as deleting the locked directory itself.
func (d *data) retentionLocked(path string) bool {
	return d.retentionLockedIn(d.settings, path)
}

// retentionLockedIn is retentionLocked evaluated against a specific settings
// snapshot. Callers that act after a request ends (upload eviction) re-read
// the settings so a lock placed in the meantime is still honoured.
func (d *data) retentionLockedIn(set *settings.Settings, path string) bool {
	path = slashClean(path)
	if d.checkerPrefix != "" {
		path = gopath.Join(d.checkerPrefix, path)
	}

	inside, ancestor := set.RetentionRelation(d.user.ID, path, d.server.CaseInsensitiveFs)
	if inside || ancestor {
		return true
	}

	return d.retentionAliasLocked(set, path)
}

// retentionGuard returns ErrRetentionLocked when path is protected at the time
// of the call. Every mutating handler consults it, so a lock stops overwrites,
// renames, moves, deletions and TUS completion consistently across the entry
// points. Reads deliberately do not.
func (d *data) retentionGuard(path string) error {
	if d.retentionLocked(path) {
		return fberrors.ErrRetentionLocked
	}
	return nil
}

// checkRetention enforces retentionGuard and returns the HTTP response to use
// when it trips.
func (d *data) checkRetention(path string) (int, error) {
	err := d.retentionGuard(path)
	if err == nil {
		return 0, nil
	}
	return errToStatus(err), err
}

func handle(fn handleFunc, prefix string, store *storage.Storage, server *settings.Server) http.Handler {
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		for k, v := range globalHeaders {
			w.Header().Set(k, v)
		}

		settings, err := store.Settings.Get()
		if err != nil {
			log.Fatalf("ERROR: couldn't get settings: %v\n", err)
			return
		}

		status, err := fn(w, r, &data{
			Runner:   &runner.Runner{Enabled: server.EnableExec, Settings: settings},
			store:    store,
			settings: settings,
			server:   server,
		})

		if status >= 400 || err != nil {
			clientIP := realip.FromRequest(r)
			log.Printf("%s: %v %s %v", r.URL.Path, status, clientIP, err)
		}

		if status != 0 {
			txt := http.StatusText(status)
			if status == http.StatusBadRequest && err != nil {
				txt += " (" + err.Error() + ")"
			}
			http.Error(w, strconv.Itoa(status)+" "+txt, status)
			return
		}
	})

	return stripPrefix(prefix, handler)
}
