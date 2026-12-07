package fbhttp

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	gopath "path"
	"sort"
	"strconv"
	"strings"

	"github.com/gorilla/mux"

	"github.com/filebrowser/filebrowser/v2/delegate"
	fberrors "github.com/filebrowser/filebrowser/v2/errors"
	"github.com/filebrowser/filebrowser/v2/files"
	"github.com/filebrowser/filebrowser/v2/users"
)

// canManageDir reports whether u may delegate (or keep delegating) the
// directory at path: admins always may; anyone else needs full write control
// (create, modify, rename and delete) and the rules must still allow the path.
// A delegation is only as strong as the delegator's own standing, so this is
// evaluated both when the delegation is created and on every delegated write.
func (d *data) canManageDir(u *users.User, path string) bool {
	if u.Perm.Admin {
		return true
	}
	if !u.Perm.Create || !u.Perm.Modify || !u.Perm.Rename || !u.Perm.Delete {
		return false
	}
	return checkRules(d.settings, u, path)
}

// delegatedWritable reports whether the requesting user holds an active
// delegation covering path. Everything is re-evaluated from the store on every
// call, so a revocation, a rule change on the delegator, or a move of the
// delegated directory takes effect on the very next request:
//
//   - the delegation must still exist (revocation removes the row);
//   - the delegated directory must still exist as a directory at its recorded
//     path (a move or deletion voids the grant, and the grant never follows
//     the directory to its new location);
//   - the delegator must still be able to manage the directory (rule or
//     permission changes on the delegator void the grant);
//   - path must resolve on disk to inside the delegated subtree, so neither a
//     symlink nor a path alias can carry the write outside it.
func (d *data) delegatedWritable(path string) bool {
	path = gopath.Clean("/" + path)

	delegations, err := d.store.Delegate.FindByUserID(d.user.ID)
	if err != nil {
		return false
	}

	for _, del := range delegations {
		root := gopath.Clean("/" + del.Path)
		if path != root && !strings.HasPrefix(path, root+"/") {
			continue
		}

		info, err := d.user.Fs.Stat(root)
		if err != nil || !info.IsDir() {
			continue
		}

		owner, err := d.store.Users.Get(d.server.Root, d.server.FollowExternalSymlinks, del.OwnerID)
		if err != nil || !d.canManageDir(owner, root) {
			continue
		}

		ok, err := files.ResolveWithin(d.user.Fs, root, path)
		if err != nil || !ok {
			continue
		}

		return true
	}

	return false
}

// canCreate reports whether the user may create at path, either through their
// own permissions or through a delegation.
func (d *data) canCreate(path string) bool {
	return d.user.Perm.Create || d.delegatedWritable(path)
}

// canModify reports whether the user may modify path, either through their own
// permissions or through a delegation.
func (d *data) canModify(path string) bool {
	return d.user.Perm.Modify || d.delegatedWritable(path)
}

// canRename reports whether the user may rename src to dst. A delegation only
// covers renames where both ends stay inside the delegated subtree.
func (d *data) canRename(src, dst string) bool {
	return d.user.Perm.Rename || (d.delegatedWritable(src) && d.delegatedWritable(dst))
}

type delegationBody struct {
	Path     string `json:"path"`
	UserID   uint   `json:"userID"`
	Username string `json:"username"`
}

var delegationListHandler = withUser(func(w http.ResponseWriter, r *http.Request, d *data) (int, error) {
	var (
		all []*delegate.Delegation
		err error
	)
	if d.user.Perm.Admin {
		all, err = d.store.Delegate.All()
	} else {
		var owned, received []*delegate.Delegation
		owned, err = d.store.Delegate.FindByOwnerID(d.user.ID)
		if err == nil || errors.Is(err, fberrors.ErrNotExist) {
			received, err = d.store.Delegate.FindByUserID(d.user.ID)
		}
		all = mergeDelegations(owned, received)
	}
	if errors.Is(err, fberrors.ErrNotExist) {
		return renderJSON(w, r, []*delegate.Delegation{})
	}
	if err != nil {
		return http.StatusInternalServerError, err
	}

	sort.Slice(all, func(i, j int) bool {
		if all[i].OwnerID != all[j].OwnerID {
			return all[i].OwnerID < all[j].OwnerID
		}
		return all[i].ID < all[j].ID
	})

	return renderJSON(w, r, all)
})

func mergeDelegations(a, b []*delegate.Delegation) []*delegate.Delegation {
	seen := map[uint]bool{}
	out := make([]*delegate.Delegation, 0, len(a)+len(b))
	for _, d := range append(a, b...) {
		if d == nil || seen[d.ID] {
			continue
		}
		seen[d.ID] = true
		out = append(out, d)
	}
	return out
}

var delegationPostHandler = withUser(func(w http.ResponseWriter, r *http.Request, d *data) (int, error) {
	var body delegationBody
	if r.Body == nil {
		return http.StatusBadRequest, nil
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		return http.StatusBadRequest, fmt.Errorf("failed to decode body: %w", err)
	}
	defer r.Body.Close()

	p := gopath.Clean("/" + body.Path)
	if p == "/" {
		// Delegating the root would just widen the member's whole-root write
		// access — the exact blunt instrument this feature replaces.
		return http.StatusBadRequest, fmt.Errorf("cannot delegate the scope root")
	}

	// The delegated directory must exist and be a directory; d.user.Fs is
	// scoped, so a symlink escaping the scope is refused here as well.
	info, err := d.user.Fs.Stat(p)
	if err != nil {
		return errToStatus(err), err
	}
	if !info.IsDir() {
		return http.StatusBadRequest, fmt.Errorf("path is not a directory")
	}

	// The delegator must be able to manage the directory.
	if !d.canManageDir(d.user, p) {
		return http.StatusForbidden, nil
	}

	target, status, err := d.findDelegationTarget(&body)
	if err != nil {
		return status, err
	}
	if target.ID == d.user.ID {
		return http.StatusBadRequest, fmt.Errorf("cannot delegate to yourself")
	}

	// Reject exact duplicates.
	if existing, err := d.store.Delegate.FindByUserID(target.ID); err == nil {
		for _, del := range existing {
			if del.OwnerID == d.user.ID && gopath.Clean("/"+del.Path) == p {
				return http.StatusConflict, nil
			}
		}
	}

	del := &delegate.Delegation{
		OwnerID: d.user.ID,
		UserID:  target.ID,
		Path:    p,
	}
	if err := d.store.Delegate.Save(del); err != nil {
		return http.StatusInternalServerError, err
	}

	return renderJSON(w, r, del)
})

func (d *data) findDelegationTarget(body *delegationBody) (*users.User, int, error) {
	switch {
	case body.UserID != 0:
		u, err := d.store.Users.Get(d.server.Root, d.server.FollowExternalSymlinks, body.UserID)
		if err != nil {
			return nil, errToStatus(err), err
		}
		return u, 0, nil
	case body.Username != "":
		u, err := d.store.Users.Get(d.server.Root, d.server.FollowExternalSymlinks, body.Username)
		if err != nil {
			return nil, errToStatus(err), err
		}
		return u, 0, nil
	default:
		return nil, http.StatusBadRequest, fmt.Errorf("missing userID or username")
	}
}

var delegationDeleteHandler = withUser(func(_ http.ResponseWriter, r *http.Request, d *data) (int, error) {
	id, err := strconv.ParseUint(mux.Vars(r)["id"], 10, 64)
	if err != nil {
		return http.StatusBadRequest, nil
	}

	del, err := d.store.Delegate.Get(uint(id))
	if err != nil {
		return errToStatus(err), err
	}

	// Only the delegator or an admin may revoke.
	if del.OwnerID != d.user.ID && !d.user.Perm.Admin {
		return http.StatusForbidden, nil
	}

	if err := d.store.Delegate.Delete(uint(id)); err != nil {
		return errToStatus(err), err
	}

	return http.StatusNoContent, nil
})
