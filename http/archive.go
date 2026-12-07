package fbhttp

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"

	"github.com/filebrowser/filebrowser/v2/archivetask"
	"github.com/filebrowser/filebrowser/v2/settings"
	"github.com/filebrowser/filebrowser/v2/storage"
)

const maxArchiveCreateBody = 1 << 20 // 1 MiB

// archiveAPIPrefix is the path prefix (after any BaseURL strip) of the async
// archive API. The handler is mounted with an empty strip prefix so it sees
// the full path and dispatches the resource id/action itself.
const archiveAPIPrefix = "/api/archives"

type archiveCreateBody struct {
	Path  string   `json:"path"`
	Files []string `json:"files"`
	Algo  string   `json:"algo"`
	Name  string   `json:"name"`
}

// ArchiveOption customizes the archive manager constructed by NewHandler.
type ArchiveOption func(*archiveOptions)

type archiveOptions struct {
	dir string
	mgr *archivetask.Manager
}

// WithArchiveDir sets the private directory where finalized archive ZIPs and
// temp files are stored. Defaults to a directory under the OS temp folder.
func WithArchiveDir(dir string) ArchiveOption {
	return func(o *archiveOptions) { o.dir = dir }
}

// WithArchiveManager injects an existing manager (used by tests and embedders
// that want to control lifecycle/hooks).
func WithArchiveManager(mgr *archivetask.Manager) ArchiveOption {
	return func(o *archiveOptions) { o.mgr = mgr }
}

func newArchiveManager(store *storage.Storage, server *settings.Server, opts ...ArchiveOption) (*archivetask.Manager, error) {
	o := &archiveOptions{}
	for _, opt := range opts {
		opt(o)
	}
	if o.mgr != nil {
		return o.mgr, nil
	}
	dir := o.dir
	if strings.TrimSpace(dir) == "" {
		dir = filepath.Join(os.TempDir(), "filebrowser-archive-jobs")
	}
	return archivetask.NewManager(archivetask.Config{
		Store: store.ArchiveTasks,
		Dir:   dir,
		LoadUser: func(userID uint) (*archivetask.FsUser, error) {
			u, err := store.Users.Get(server.Root, server.FollowExternalSymlinks, userID)
			if err != nil {
				return nil, err
			}
			return &archivetask.FsUser{ID: u.ID, Download: u.Perm.Download, Fs: u.Fs}, nil
		},
	})
}

// archiveTaskView is the JSON representation of a task with the claim URL.
type archiveTaskView struct {
	*archivetask.Task
	DownloadURL string `json:"downloadUrl"`
}

func archiveView(t *archivetask.Task) archiveTaskView {
	return archiveTaskView{Task: t, DownloadURL: archiveAPIPrefix + "/" + t.ID + "/download"}
}

func writeArchiveJSON(w http.ResponseWriter, status int, v interface{}) (int, error) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	enc := json.NewEncoder(w)
	if err := enc.Encode(v); err != nil {
		return http.StatusInternalServerError, err
	}
	return 0, nil
}

// archiveTaskHandler dispatches the /api/archives API:
//
//	GET    /api/archives                list the caller's tasks
//	POST   /api/archives                create a task (JSON body or query)
//	GET    /api/archives/{id}           task status/progress
//	DELETE /api/archives/{id}           cancel + delete a task
//	GET    /api/archives/{id}/download  claim the finished ZIP
//	POST   /api/archives/{id}/cancel    cancel a live task
//	POST   /api/archives/{id}/retry     retry a failed/canceled task
//
// POST /api/archives/<path...> (where the first segment is not a task id) is
// accepted as the raw-style create form with the resource path in the URL.
func archiveTaskHandler(mgr *archivetask.Manager) handleFunc {
	return withUser(func(w http.ResponseWriter, r *http.Request, d *data) (int, error) {
		// Async archives are a download capability: without the current
		// Download permission no archive API is usable, and a permission
		// revocation immediately blocks every claim.
		if !d.user.Perm.Download {
			return http.StatusForbidden, nil
		}

		rel := strings.TrimPrefix(r.URL.Path, archiveAPIPrefix)
		parts := splitArchivePath(rel)

		if len(parts) == 0 {
			switch r.Method {
			case http.MethodGet:
				return archiveList(w, r, d, mgr)
			case http.MethodPost:
				return archiveCreate(w, r, d, mgr, archiveCreateInput{})
			default:
				return http.StatusMethodNotAllowed, nil
			}
		}

		id := parts[0]

		if len(parts) == 1 {
			switch r.Method {
			case http.MethodGet:
				return archiveGet(w, d, mgr, id)
			case http.MethodDelete:
				return archiveDelete(w, d, mgr, id)
			case http.MethodPost:
				// Raw-style creation with the resource path in the URL. An
				// existing owned task id means the client used the wrong
				// action; otherwise the whole suffix is the resource path.
				if _, err := mgr.GetForUser(id, d.user.ID); err == nil {
					return http.StatusMethodNotAllowed, nil
				} else if !errors.Is(err, archivetask.ErrNotFound) && !errors.Is(err, archivetask.ErrNotOwned) {
					return http.StatusInternalServerError, err
				}
				return archiveCreate(w, r, d, mgr, archiveCreateInput{ResourcePath: rel})
			default:
				return http.StatusMethodNotAllowed, nil
			}
		}

		if len(parts) == 2 {
			switch parts[1] {
			case "download":
				if r.Method != http.MethodGet {
					return http.StatusMethodNotAllowed, nil
				}
				return archiveDownload(w, r, d, mgr, id)
			case "cancel":
				if r.Method != http.MethodPost {
					return http.StatusMethodNotAllowed, nil
				}
				return archiveCancel(w, d, mgr, id)
			case "retry":
				if r.Method != http.MethodPost {
					return http.StatusMethodNotAllowed, nil
				}
				return archiveRetry(w, d, mgr, id)
			}
		}

		return http.StatusNotFound, nil
	})
}

func splitArchivePath(rel string) []string {
	rel = strings.Trim(rel, "/")
	if rel == "" {
		return nil
	}
	return strings.Split(rel, "/")
}

func archiveList(w http.ResponseWriter, _ *http.Request, d *data, mgr *archivetask.Manager) (int, error) {
	tasks, err := mgr.ListForUser(d.user.ID)
	if err != nil {
		return http.StatusInternalServerError, err
	}
	views := make([]archiveTaskView, 0, len(tasks))
	for _, t := range tasks {
		views = append(views, archiveView(t))
	}
	return writeArchiveJSON(w, http.StatusOK, views)
}

func archiveGet(w http.ResponseWriter, d *data, mgr *archivetask.Manager, id string) (int, error) {
	t, err := mgr.GetForUser(id, d.user.ID)
	if err != nil {
		return archiveStoreError(w, err)
	}
	return writeArchiveJSON(w, http.StatusOK, archiveView(t))
}

func archiveDelete(w http.ResponseWriter, d *data, mgr *archivetask.Manager, id string) (int, error) {
	if err := mgr.Delete(id, d.user.ID); err != nil {
		return archiveStoreError(w, err)
	}
	return writeArchiveJSON(w, http.StatusOK, map[string]any{"id": id, "deleted": true})
}

func archiveCancel(w http.ResponseWriter, d *data, mgr *archivetask.Manager, id string) (int, error) {
	t, err := mgr.Cancel(id, d.user.ID)
	if err != nil {
		return archiveStoreError(w, err)
	}
	return writeArchiveJSON(w, http.StatusOK, archiveView(t))
}

func archiveRetry(w http.ResponseWriter, d *data, mgr *archivetask.Manager, id string) (int, error) {
	t, err := mgr.Retry(id, d.user.ID)
	if err != nil {
		return archiveStoreError(w, err)
	}
	return writeArchiveJSON(w, http.StatusOK, archiveView(t))
}

func archiveStoreError(w http.ResponseWriter, err error) (int, error) {
	switch {
	case errors.Is(err, archivetask.ErrNotFound), errors.Is(err, archivetask.ErrNotOwned):
		// Ownership mismatch is indistinguishable from a missing id so task
		// ids cannot be probed across users.
		return http.StatusNotFound, nil
	case errors.Is(err, archivetask.ErrConflict):
		return http.StatusConflict, err
	case errors.Is(err, archivetask.ErrExpired):
		return http.StatusGone, err
	case errors.Is(err, archivetask.ErrNotReady):
		return http.StatusConflict, err
	default:
		return http.StatusInternalServerError, err
	}
}

func archiveCreate(w http.ResponseWriter, r *http.Request, d *data, mgr *archivetask.Manager, fallback archiveCreateInput) (int, error) {
	in := fallback

	// JSON body (the primary API). A body without a JSON content type is
	// ignored in favor of query parameters, matching curl-style usage.
	if r.Body != nil && strings.Contains(r.Header.Get("Content-Type"), "application/json") {
		r.Body = http.MaxBytesReader(w, r.Body, maxArchiveCreateBody)
		var body archiveCreateBody
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			return http.StatusBadRequest, err
		}
		if body.Path != "" {
			in.ResourcePath = body.Path
		}
		if len(body.Files) > 0 {
			in.Files = body.Files
		}
		if body.Algo != "" {
			in.Algo = body.Algo
		}
		if body.Name != "" {
			in.Name = body.Name
		}
	}

	q := r.URL.Query()
	if p := strings.TrimSpace(q.Get("path")); p != "" {
		in.ResourcePath = p
	}
	if q.Has("files") {
		names := make([]string, 0)
		for _, raw := range strings.Split(q.Get("files"), ",") {
			name, err := url.QueryUnescape(strings.ReplaceAll(raw, "+", "%2B"))
			if err != nil {
				return http.StatusBadRequest, err
			}
			if strings.TrimSpace(name) != "" {
				names = append(names, name)
			}
		}
		in.Files = names
	}
	if a := strings.TrimSpace(q.Get("algo")); a != "" {
		in.Algo = a
	}
	if n := strings.TrimSpace(q.Get("name")); n != "" {
		in.Name = n
	}

	entries, downloadName, err := freezeArchiveManifest(d, in)
	if err != nil {
		var badReq *archiveBadRequestError
		if errors.As(err, &badReq) {
			return http.StatusBadRequest, err
		}
		return errToStatus(err), err
	}

	task, deduped, err := mgr.Create(archivetask.Spec{
		UserID:  d.user.ID,
		Algo:    "zip",
		Name:    downloadName,
		Entries: entries,
	})
	if err != nil {
		if errors.Is(err, archivetask.ErrEmptyManifest) {
			return http.StatusBadRequest, err
		}
		return http.StatusInternalServerError, err
	}

	status := http.StatusCreated
	if deduped {
		status = http.StatusOK
	}
	view := archiveView(task)
	return writeArchiveJSON(w, status, view)
}

// archiveDownload is the claim endpoint. It re-authenticates via withUser
// (the user record is freshly loaded, so revoked permissions take effect),
// re-checks the current rules against the frozen manifest, then streams the
// finalized ZIP with Range support via http.ServeContent.
func archiveDownload(w http.ResponseWriter, r *http.Request, d *data, mgr *archivetask.Manager, id string) (int, error) {
	claimed, err := mgr.OpenForDownload(id, d.user.ID)
	if err != nil {
		return archiveStoreError(w, err)
	}
	defer claimed.File.Close()

	// Permission may have changed after the task was created. Re-evaluate the
	// current rule set (global + user rules, dotfile policy) against every
	// frozen source path; a tightening must block the old artifact.
	for _, e := range claimed.Task.Entries {
		if !d.Check(e.Source) {
			return http.StatusForbidden, nil
		}
	}

	w.Header().Set("Content-Disposition", "attachment; filename*=utf-8''"+url.PathEscape(claimed.Task.Name))
	w.Header().Set("Content-Type", "application/zip")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Content-Security-Policy", `script-src 'none';`)

	modTime := claimed.Task.CreatedAt
	if claimed.Task.FinishedAt != nil {
		modTime = *claimed.Task.FinishedAt
	}
	http.ServeContent(w, r, claimed.Task.Name, modTime, claimed.File)
	return 0, nil
}
