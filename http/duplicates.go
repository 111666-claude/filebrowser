package fbhttp

import (
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"os"

	"github.com/filebrowser/filebrowser/v2/duplicates"
	"github.com/filebrowser/filebrowser/v2/files"
)

// Client-supplied scan bounds are clamped to these hard ceilings so an
// authenticated request cannot make the server enumerate or hash an unbounded
// tree. The duplicates package's own defaults apply when a field is omitted.
const (
	dupHardMaxFiles     = 1_000_000
	dupHardMaxFileSize  = int64(64) << 30
	dupHardMaxHashBytes = int64(64) << 30
	dupHardMaxGroups    = 10_000
	dupMaxRequestBody   = 1 << 20 // 1 MiB
)

// duplicatesScanRequest is the POST /api/duplicates/scan body. Every field is
// optional; the scan always runs inside the authenticated user's scoped
// filesystem and rules.
type duplicatesScanRequest struct {
	Path         string `json:"path"`
	Algorithm    string `json:"algorithm"`
	MaxFiles     int    `json:"maxFiles"`
	MaxFileSize  int64  `json:"maxFileSize"`
	MaxHashBytes int64  `json:"maxHashBytes"`
	MaxGroups    int    `json:"maxGroups"`
}

// duplicatesScanResponse pairs the preview report with a server-side plan ID
// used by the confirm call.
type duplicatesScanResponse struct {
	PlanID string             `json:"planId"`
	Report *duplicates.Report `json:"report"`
}

// duplicatesConfirmRequest is the POST /api/duplicates/confirm body. The
// preferred flow references the planId from the scan response; Report may be
// supplied instead for a stateless echo of a preview. Keep maps group ID
// (the digest) to the path of the copy to retain.
type duplicatesConfirmRequest struct {
	PlanID string             `json:"planId"`
	Keep   map[string]string  `json:"keep"`
	Report *duplicates.Report `json:"report,omitempty"`
}

type duplicatesConfirmResponse struct {
	Result *duplicates.Result `json:"result"`
}

// duplicatesScanHandler runs the bounded two-stage scan and stores the preview
// report in plans for the subsequent confirmation.
func duplicatesScanHandler(plans *duplicates.PlanStore) handleFunc {
	return withUser(func(w http.ResponseWriter, r *http.Request, d *data) (int, error) {
		var req duplicatesScanRequest
		if r.Body != nil {
			r.Body = http.MaxBytesReader(w, r.Body, dupMaxRequestBody)
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil && !errors.Is(err, io.EOF) {
				return http.StatusBadRequest, err
			}
		}

		opts := duplicates.Options{
			Root:         req.Path,
			Algorithm:    req.Algorithm,
			MaxFiles:     clampDupInt(req.MaxFiles, duplicates.DefaultMaxFiles, dupHardMaxFiles),
			MaxFileSize:  clampDupInt64(req.MaxFileSize, duplicates.DefaultMaxFileSize, dupHardMaxFileSize),
			MaxHashBytes: clampDupInt64(req.MaxHashBytes, duplicates.DefaultMaxHashBytes, dupHardMaxHashBytes),
			MaxGroups:    clampDupInt(req.MaxGroups, duplicates.DefaultMaxGroups, dupHardMaxGroups),
			// d implements rules.Checker: user/server rules and HideDotfiles
			// are applied to every enumerated and returned path.
			Checker: d,
		}

		report, err := duplicates.NewScanner(d.user.Fs).Scan(r.Context(), opts)
		if err != nil {
			switch {
			case errors.Is(err, os.ErrPermission):
				return http.StatusForbidden, err
			case errors.Is(err, duplicates.ErrInvalidOptions):
				return http.StatusBadRequest, err
			default:
				return http.StatusInternalServerError, err
			}
		}

		planID := plans.Put(report)
		return renderJSON(w, r, duplicatesScanResponse{PlanID: planID, Report: report})
	})
}

// duplicatesConfirmHandler re-verifies every target against the stored preview
// and performs the safe deletions, reporting per-file outcomes. Only users
// with the Delete permission may call it. Each verified removal runs through
// the runner's delete hooks, and associated shares/thumbnails are cleaned up
// best-effort, matching the single-resource delete handler.
func duplicatesConfirmHandler(plans *duplicates.PlanStore, fileCache FileCache) handleFunc {
	return withUser(func(w http.ResponseWriter, r *http.Request, d *data) (int, error) {
		if !d.user.Perm.Delete {
			return http.StatusForbidden, nil
		}

		r.Body = http.MaxBytesReader(w, r.Body, dupMaxRequestBody)
		var req duplicatesConfirmRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			return http.StatusBadRequest, err
		}

		report, status, err := resolveDupPlan(plans, &req)
		if err != nil {
			return status, err
		}

		entriesByPath := make(map[string]*duplicates.Entry)
		for _, g := range report.Groups {
			for _, e := range g.Entries {
				entriesByPath[e.Path] = e
			}
		}

		result, err := duplicates.Confirm(r.Context(), d.user.Fs, report, duplicates.ConfirmOptions{
			Keep:    req.Keep,
			Checker: d, // re-evaluate current rules at confirmation time
			// The global Delete permission was checked above; the callback
			// keeps the core flow self-contained for library callers.
			CanDelete: func(string) bool { return d.user.Perm.Delete },
			// Route the actual unlink through the hook runner so
			// before_delete/after_delete commands fire per removed file with
			// the same FILE/SCOPE environment the regular delete uses. A
			// hook failure surfaces as a failed item (and the file survives).
			Remove: func(p string) error {
				return d.RunHook(func() error {
					return d.user.Fs.Remove(p)
				}, "delete", p, "", d.user)
			},
		})
		if err != nil {
			if errors.Is(err, duplicates.ErrInvalidPlan) {
				return http.StatusBadRequest, err
			}
			return http.StatusInternalServerError, err
		}

		// Best-effort companion cleanup for the files that were actually
		// removed. Failures here must not rewrite the per-file deletion
		// results or fail the request: the files are already gone and the
		// batch report is the authoritative outcome.
		for _, gr := range result.Groups {
			for _, it := range gr.Items {
				if it.Status != duplicates.StatusDeleted {
					continue
				}
				if shareErr := d.store.Share.DeleteWithPathPrefix(it.Path, d.user.ID); shareErr != nil {
					log.Printf("WARNING: error(s) deleting shares for duplicate %s: %v", it.Path, shareErr)
				}
				if fileCache != nil {
					fi := &files.FileInfo{Path: it.Path, Fs: d.user.Fs}
					if e := entriesByPath[it.Path]; e != nil {
						fi.ModTime = e.ModTime
					}
					if thumbErr := delThumbs(r.Context(), fileCache, fi); thumbErr != nil {
						log.Printf("WARNING: error deleting thumbnails for duplicate %s: %v", it.Path, thumbErr)
					}
				}
			}
		}

		// The plan is retained until its TTL so a client can retry a partial
		// batch; re-confirmation re-verifies current state and reports the
		// already-removed items as missing rather than deleting twice.
		return renderJSON(w, r, duplicatesConfirmResponse{Result: result})
	})
}

// resolveDupPlan loads the server-side plan referenced by the request or uses
// the inline echoed report. The returned status is the HTTP status to return
// when err is non-nil.
func resolveDupPlan(plans *duplicates.PlanStore, req *duplicatesConfirmRequest) (*duplicates.Report, int, error) {
	if req.PlanID != "" {
		report, err := plans.Get(req.PlanID)
		if err != nil {
			if errors.Is(err, duplicates.ErrPlanExpired) {
				return nil, http.StatusGone, err
			}
			return nil, http.StatusNotFound, err
		}
		return report, 0, nil
	}
	if req.Report != nil {
		return req.Report, 0, nil
	}
	return nil, http.StatusBadRequest, duplicates.ErrInvalidPlan
}

func clampDupInt(v, def, hardMax int) int {
	if v <= 0 {
		return def
	}
	if v > hardMax {
		return hardMax
	}
	return v
}

func clampDupInt64(v, def, hardMax int64) int64 {
	if v <= 0 {
		return def
	}
	if v > hardMax {
		return hardMax
	}
	return v
}
