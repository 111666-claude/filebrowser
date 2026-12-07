package fbhttp

import (
	"context"
	"errors"
	"net/http"
	"path/filepath"
	"strings"

	"github.com/filebrowser/filebrowser/v2/files"
	"github.com/filebrowser/filebrowser/v2/search"
)

// publicShareSearchHandler serves a bounded, read-only name search inside a
// directory share. It reuses the share link authentication (password or the
// per-share token), the expiry enforced by share.Storage.GetByHash, the
// owner's permissions and rules, and the symlink-confining filesystem built
// for share browsing. Unlike withHashFile it returns a capped JSON result
// set instead of a single FileInfo.
var publicShareSearchHandler = handleShareSearch

func handleShareSearch(w http.ResponseWriter, r *http.Request, d *data) (int, error) {
	hash := shareHashFromPath(r.URL.Path)
	if hash == "" {
		return http.StatusBadRequest, nil
	}

	// GetByHash transparently removes and rejects expired links and returns
	// ErrNotExist for revoked (deleted) links, so both revocation and expiry
	// close the search endpoint immediately.
	link, err := d.store.Share.GetByHash(hash)
	if err != nil {
		return errToStatus(err), err
	}

	status, err := authenticateShareRequest(r, link)
	if status != 0 || err != nil {
		return status, err
	}

	user, err := d.store.Users.Get(d.server.Root, d.server.FollowExternalSymlinks, link.UserID)
	if err != nil {
		return errToStatus(err), err
	}
	if !user.Perm.Share || !user.Perm.Download {
		return http.StatusForbidden, nil
	}
	d.user = user

	// Resolve the share root against the owner's CURRENT filesystem state on
	// every request. The stored Path is a lexical path in the owner's scope:
	// if the root directory was moved or renamed, Stat fails with
	// ErrNotExist and the search (and any result link) is no longer served.
	rootInfo, err := d.user.Fs.Stat(link.Path)
	if err != nil {
		return errToStatus(err), err
	}
	if !rootInfo.IsDir() {
		// Legacy shares created on a single file never get subtree search.
		return http.StatusBadRequest, errors.New("share search is only supported for directory shares")
	}

	query := r.URL.Query().Get("query")
	if strings.TrimSpace(query) == "" {
		return http.StatusBadRequest, errors.New("missing search query")
	}

	// Always root a symlink-confining ScopedFs at the share path, even when
	// the global FollowExternalSymlinks option is enabled: a search index
	// must never contain files reached through a link escaping the share.
	d.checkerPrefix = filepath.Clean(link.Path)
	shareFs := files.NewScopedFs(d.user.Fs, link.Path)

	report, err := search.SearchShare(r.Context(), shareFs, query,
		search.MaxShareSearchDepth, search.MaxShareSearchResults, d)
	if err != nil {
		// The client went away; nothing useful to report.
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return 0, nil
		}
		return http.StatusInternalServerError, err
	}

	return renderJSON(w, r, report)
}

// shareHashFromPath extracts the share hash from a path whose route prefix
// has already been stripped. It accepts both "<hash>" (the
// /api/public/share-search/<hash> route) and "<hash>/search" (the nested
// /api/public/share/<hash>/search route).
func shareHashFromPath(p string) string {
	p = strings.TrimPrefix(p, "/")
	if i := strings.IndexByte(p, '/'); i >= 0 {
		p = p[:i]
	}
	return strings.TrimSpace(p)
}
