package fbhttp

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"path"
	"strings"
	"time"

	fberrors "github.com/filebrowser/filebrowser/v2/errors"
	"github.com/filebrowser/filebrowser/v2/files"
	"github.com/spf13/afero"
)

// Batch rename (preview + confirm) for ordinary files that all live in one
// directory.
//
// The flow is deliberately two-phase at the API level:
//
//  1. POST /api/resources/batch-rename/preview runs the full validation
//     (same directory, regular files, rules, duplicate sources/targets,
//     existing destinations that are not part of the batch) and returns a
//     plan. Every actionable row carries the source file's identity
//     (device/inode plus size/mtime) so the client can echo it back.
//  2. POST /api/resources/batch-rename/commit re-runs the *same* validation
//     against the live filesystem and compares the echoed identities. The
//     batch is executed only when every row is still executable.
//
// Execution stages every source to a private temp name in the same directory
// first (so A->B / B->A cycles and arbitrary permutations are possible), then
// performs the logical renames one by one inside the ordinary "rename" hooks.
// Any failure rolls the staged files back to their original paths.

const (
	batchRenameMaxItems = 1000
	batchRenameMaxBody  = 8 << 20 // 8 MiB
	batchTempPrefix     = ".fb-batch-rename-"
	batchRollbackPrefix = ".fb-batch-rollback-"

	// Issue codes returned in BatchRenameIssue.Code. They are stable API
	// identifiers; the frontend localizes them.
	issueInvalidName      = "invalid_name"
	issueOutsideDirectory = "outside_directory"
	issueSourceMissing    = "source_missing"
	issueSourceNotRegular = "source_not_regular"
	issuePermissionDenied = "permission_denied"
	issueDuplicateSource  = "duplicate_source"
	issueDuplicateTarget  = "duplicate_target"
	issueTargetConflict   = "target_conflict"
	issueIdentityMismatch = "identity_mismatch"
	issueStatFailed       = "stat_failed"
	issueTooManyItems     = "too_many_items"
	issueEmptyBatch       = "empty_batch"
	issueRequestBody      = "invalid_request_body"
)

// BatchFileIdentity identifies the exact directory entry a preview row was
// built from. Dev/Ino are best-effort and omitted on platforms that do not
// expose them; Size and ModTime are always compared.
type BatchFileIdentity struct {
	Dev     uint64    `json:"dev,omitempty"`
	Ino     uint64    `json:"ino,omitempty"`
	Size    int64     `json:"size"`
	ModTime time.Time `json:"modified"`
}

// BatchRenameItem is one row of a batch rename request. Paths are virtual,
// "/"-separated paths relative to the authenticated user's scope.
type BatchRenameItem struct {
	From     string             `json:"from"`
	To       string             `json:"to"`
	Identity *BatchFileIdentity `json:"identity,omitempty"`
}

// BatchRenameRequest is the body of both preview and commit.
type BatchRenameRequest struct {
	Dir   string            `json:"dir"`
	Items []BatchRenameItem `json:"items"`
}

// BatchRenameIssue describes one blocking (or informational) problem attached
// to a row. Index is the request row index; -1 for request-wide problems.
type BatchRenameIssue struct {
	Code    string `json:"code"`
	Message string `json:"message"`
	Index   int    `json:"index"`
	Path    string `json:"path,omitempty"`
}

// BatchRenameRow is one row of a preview/commit plan response.
type BatchRenameRow struct {
	Index    int                `json:"index"`
	From     string             `json:"from"`
	To       string             `json:"to"`
	State    string             `json:"state"` // ready | blocked | unchanged
	Issues   []BatchRenameIssue `json:"issues"`
	Identity *BatchFileIdentity `json:"identity,omitempty"`
}

// BatchRenamePlan is the preview response and the conflict payload of a
// rejected commit.
type BatchRenamePlan struct {
	Dir        string             `json:"dir"`
	Ready      bool               `json:"ready"`
	Count      int                `json:"count"`
	Actionable int                `json:"actionable"`
	Rows       []BatchRenameRow   `json:"rows"`
	Issues     []BatchRenameIssue `json:"issues,omitempty"`
}

// BatchRenameCommitResponse is returned after a successful commit.
type BatchRenameCommitResponse struct {
	OK      bool             `json:"ok"`
	Dir     string           `json:"dir"`
	Renamed int              `json:"renamed"`
	Rows    []BatchRenameRow `json:"rows"`
}

// batchStep is the executable form of a ready row.
type batchStep struct {
	index    int
	from     string
	to       string
	identity BatchFileIdentity
	tmp      string // private staging path (phase A)
}

// batchPlan bundles the response DTO with the executable steps.
type batchPlan struct {
	resp  BatchRenamePlan
	steps []*batchStep
}

func decodeBatchRenameRequest(w http.ResponseWriter, r *http.Request) (*BatchRenameRequest, error) {
	if r.Body != nil {
		r.Body = http.MaxBytesReader(w, r.Body, batchRenameMaxBody)
	}

	var req BatchRenameRequest
	dec := json.NewDecoder(r.Body)
	if err := dec.Decode(&req); err != nil {
		return nil, fmt.Errorf("%s: %w", issueRequestBody, fberrors.ErrInvalidRequestParams)
	}
	if len(req.Items) == 0 {
		return nil, fmt.Errorf("%s: %w", issueEmptyBatch, fberrors.ErrInvalidRequestParams)
	}
	if len(req.Items) > batchRenameMaxItems {
		return nil, fmt.Errorf("%s: %w", issueTooManyItems, fberrors.ErrInvalidRequestParams)
	}
	return &req, nil
}

func batchRenamePreviewHandler() handleFunc {
	return withUser(func(w http.ResponseWriter, r *http.Request, d *data) (int, error) {
		if !d.user.Perm.Rename {
			return http.StatusForbidden, nil
		}

		req, err := decodeBatchRenameRequest(w, r)
		if err != nil {
			return http.StatusBadRequest, err
		}

		plan := buildBatchRenamePlan(d, req, false)
		return renderJSON(w, r, plan.resp)
	})
}

func batchRenameCommitHandler(fileCache FileCache) handleFunc {
	return withUser(func(w http.ResponseWriter, r *http.Request, d *data) (int, error) {
		if !d.user.Perm.Rename {
			return http.StatusForbidden, nil
		}

		req, err := decodeBatchRenameRequest(w, r)
		if err != nil {
			return http.StatusBadRequest, err
		}

		// Re-validate everything against the current filesystem and rules.
		// The identities echoed from the preview make an out-of-band rename
		// or replacement between preview and confirm fail the whole commit.
		plan := buildBatchRenamePlan(d, req, true)
		if !plan.resp.Ready {
			writeBatchJSON(w, http.StatusConflict, plan.resp)
			return 0, nil
		}

		if err := executeBatchRename(r.Context(), d, fileCache, plan); err != nil {
			return errToStatus(err), err
		}

		rows := make([]BatchRenameRow, 0, len(plan.resp.Rows))
		for _, row := range plan.resp.Rows {
			if row.State == "ready" {
				row.State = "renamed"
			}
			rows = append(rows, row)
		}

		return renderJSON(w, r, BatchRenameCommitResponse{
			OK:      true,
			Dir:     plan.resp.Dir,
			Renamed: len(plan.steps),
			Rows:    rows,
		})
	})
}

func writeBatchJSON(w http.ResponseWriter, status int, plan BatchRenamePlan) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(plan)
}

// buildBatchRenamePlan validates the request against d's filesystem and rules.
// When verifyIdentity is true (commit), the identity echoed by the client is
// compared with the freshly stat'ed source.
func buildBatchRenamePlan(d *data, req *BatchRenameRequest, verifyIdentity bool) *batchPlan {
	plan := &batchPlan{
		resp: BatchRenamePlan{
			Dir:   slashClean(req.Dir),
			Count: len(req.Items),
			Rows:  make([]BatchRenameRow, 0, len(req.Items)),
		},
	}

	type normalized struct {
		item BatchRenameItem
		from string
		to   string
		row  *BatchRenameRow
	}
	norm := make([]*normalized, len(req.Items))

	commonDir := ""
	if plan.resp.Dir != "/" && plan.resp.Dir != "" {
		commonDir = plan.resp.Dir
	}

	// Pass 1: normalize paths and validate shape / same-directory constraint.
	for i := range req.Items {
		item := req.Items[i]
		from := slashClean(item.From)
		to := slashClean(item.To)

		plan.resp.Rows = append(plan.resp.Rows, BatchRenameRow{
			Index:  i,
			From:   from,
			To:     to,
			State:  "ready",
			Issues: []BatchRenameIssue{},
		})
		// Always mutate the slice element: the row values above are copies,
		// and issues/state recorded on a local copy would never reach the
		// response. Rows is pre-sized to len(req.Items), so the pointer
		// stays valid for the whole pass.
		row := &plan.resp.Rows[i]
		norm[i] = &normalized{item: item, from: from, to: to, row: row}

		if from == to {
			// A no-op row is harmless and never executed.
			row.State = "unchanged"
			continue
		}

		fromDir := path.Dir(from)
		toDir := path.Dir(to)
		if fromDir != toDir {
			addBatchIssue(row, issueOutsideDirectory,
				"source and destination must be in the same directory", to)
		}
		if commonDir == "" {
			commonDir = fromDir
		}
		if fromDir != commonDir || toDir != commonDir {
			addBatchIssue(row, issueOutsideDirectory,
				"all files in a batch rename must be in the same directory", from)
		}
		if plan.resp.Dir != "" && plan.resp.Dir != "/" && plan.resp.Dir != commonDir {
			addBatchIssue(row, issueOutsideDirectory,
				"requested directory does not match the paths in the batch", plan.resp.Dir)
		}

		if msg := invalidBatchName(path.Base(from)); msg != "" {
			addBatchIssue(row, issueInvalidName, msg, from)
		}
		if msg := invalidBatchName(path.Base(to)); msg != "" {
			addBatchIssue(row, issueInvalidName, msg, to)
		}
	}

	// Pass 2: duplicate source/target detection (case-folded on
	// case-insensitive filesystems).
	sourceKeys := make(map[string][]int)
	targetKeys := make(map[string][]int)
	for _, n := range norm {
		if n.row.State == "unchanged" {
			continue
		}
		sk := batchPathKey(n.from, d.server.CaseInsensitiveFs)
		tk := batchPathKey(n.to, d.server.CaseInsensitiveFs)
		sourceKeys[sk] = append(sourceKeys[sk], n.row.Index)
		targetKeys[tk] = append(targetKeys[tk], n.row.Index)
	}
	for _, indexes := range sourceKeys {
		if len(indexes) < 2 {
			continue
		}
		for _, idx := range indexes {
			others := make([]string, 0, len(indexes)-1)
			for _, other := range indexes {
				if other != idx {
					others = append(others, fmt.Sprintf("#%d", other+1))
				}
			}
			addBatchIssue(&plan.resp.Rows[idx], issueDuplicateSource,
				fmt.Sprintf("duplicate source path (also used by row(s) %s)", strings.Join(others, ", ")),
				plan.resp.Rows[idx].From)
		}
	}
	for _, indexes := range targetKeys {
		if len(indexes) < 2 {
			continue
		}
		for _, idx := range indexes {
			others := make([]string, 0, len(indexes)-1)
			for _, other := range indexes {
				if other != idx {
					others = append(others, fmt.Sprintf("#%d", other+1))
				}
			}
			addBatchIssue(&plan.resp.Rows[idx], issueDuplicateTarget,
				fmt.Sprintf("duplicate target name (also produced by row(s) %s)", strings.Join(others, ", ")),
				plan.resp.Rows[idx].To)
		}
	}

	// The set of paths that are themselves sources in this batch. A target
	// that already exists on disk is acceptable exactly when it is one of
	// these sources (the swap/cycle case): that file is staged away first.
	sourceSet := make(map[string]struct{})
	for _, n := range norm {
		if n.row.State == "unchanged" {
			continue
		}
		sourceSet[batchPathKey(n.from, d.server.CaseInsensitiveFs)] = struct{}{}
	}

	// Pass 3: live filesystem identity, type, rules and target conflicts.
	for _, n := range norm {
		row := n.row
		if row.State == "unchanged" {
			continue
		}

		if !d.Check(n.from) {
			addBatchIssue(row, issuePermissionDenied,
				"rules or permissions deny access to the source path", n.from)
		}
		if !d.Check(n.to) {
			addBatchIssue(row, issuePermissionDenied,
				"rules or permissions deny access to the destination path", n.to)
		}

		info, err := lstatBatch(d.user.Fs, n.from)
		if err != nil {
			switch {
			case os.IsNotExist(err):
				addBatchIssue(row, issueSourceMissing, "source file no longer exists", n.from)
			case os.IsPermission(err):
				addBatchIssue(row, issuePermissionDenied, "permission denied reading source", n.from)
			default:
				addBatchIssue(row, issueStatFailed, fmt.Sprintf("cannot stat source: %v", err), n.from)
			}
			continue
		}

		if !info.Mode().IsRegular() {
			addBatchIssue(row, issueSourceNotRegular,
				"only ordinary files can be batch renamed (directories and symlinks are excluded)", n.from)
			continue
		}

		identity := identityFromInfo(info)
		idCopy := identity
		row.Identity = &idCopy

		if verifyIdentity && n.item.Identity != nil {
			if !identitiesMatch(*n.item.Identity, identity) {
				addBatchIssue(row, issueIdentityMismatch,
					"the source file changed or was replaced after the preview; preview again and confirm", n.from)
			}
		}

		// Target conflict: an existing entry that is not a batch source must
		// never be overwritten. Lstat so a dangling symlink counts as an
		// existing entry too.
		targetInfo, targetErr := lstatBatch(d.user.Fs, n.to)
		switch {
		case targetErr == nil:
			if _, isSource := sourceSet[batchPathKey(n.to, d.server.CaseInsensitiveFs)]; !isSource {
				kind := "file"
				if targetInfo.Mode().IsDir() {
					kind = "directory"
				} else if targetInfo.Mode()&os.ModeSymlink != 0 {
					kind = "symlink"
				}
				addBatchIssue(row, issueTargetConflict,
					fmt.Sprintf("destination %s already exists and is not part of this batch", kind), n.to)
			}
		case os.IsNotExist(targetErr):
			// free
		case os.IsPermission(targetErr):
			addBatchIssue(row, issuePermissionDenied, "permission denied checking destination", n.to)
		default:
			addBatchIssue(row, issueStatFailed, fmt.Sprintf("cannot stat destination: %v", targetErr), n.to)
		}
	}

	// Assemble readiness and executable steps in request order.
	readyCount := 0
	for i := range plan.resp.Rows {
		row := &plan.resp.Rows[i]
		if row.State == "unchanged" {
			continue
		}
		if len(row.Issues) > 0 {
			row.State = "blocked"
			continue
		}
		row.State = "ready"
		readyCount++
		plan.steps = append(plan.steps, &batchStep{
			index:    row.Index,
			from:     row.From,
			to:       row.To,
			identity: *row.Identity,
		})
	}
	plan.resp.Actionable = readyCount
	plan.resp.Ready = readyCount > 0 && !planHasBlockingIssue(plan.resp.Rows)

	if readyCount == 0 && len(plan.resp.Rows) > 0 {
		plan.resp.Issues = append(plan.resp.Issues, BatchRenameIssue{
			Code:    issueEmptyBatch,
			Message: "no renameable rows in the request",
			Index:   -1,
		})
		plan.resp.Ready = false
	}

	return plan
}

func planHasBlockingIssue(rows []BatchRenameRow) bool {
	for i := range rows {
		if rows[i].State == "blocked" {
			return true
		}
	}
	return false
}

func addBatchIssue(row *BatchRenameRow, code, message, p string) {
	row.Issues = append(row.Issues, BatchRenameIssue{
		Code:    code,
		Message: message,
		Index:   row.Index,
		Path:    p,
	})
}

func invalidBatchName(name string) string {
	if name == "" || name == "." || name == ".." {
		return "file name must not be empty or a path marker"
	}
	if strings.ContainsRune(name, 0) {
		return "file name contains a NUL byte"
	}
	if len(name) > 255 {
		return "file name is longer than 255 bytes"
	}
	return ""
}

// batchPathKey folds path case on case-insensitive filesystems so plan-internal
// duplicate/cycle analysis agrees with the OS.
func batchPathKey(p string, caseInsensitive bool) string {
	if caseInsensitive {
		return strings.ToLower(p)
	}
	return p
}

// lstatBatch stats without following symlinks when the filesystem supports it.
func lstatBatch(fsys afero.Fs, name string) (os.FileInfo, error) {
	if lstater, ok := fsys.(afero.Lstater); ok {
		info, _, err := lstater.LstatIfPossible(name)
		return info, err
	}
	return fsys.Stat(name)
}

// executeBatchRename runs the staged two-phase commit and rolls back on any
// failure. The plan must be ready (all rows validated).
func executeBatchRename(ctx context.Context, d *data, fileCache FileCache, plan *batchPlan) error {
	ex := &batchRenameExecutor{
		d:     d,
		cache: fileCache,
		ctx:   ctx,
		steps: plan.steps,
	}
	return ex.run()
}

type batchRenameExecutor struct {
	d     *data
	cache FileCache
	ctx   context.Context
	steps []*batchStep
}

func (e *batchRenameExecutor) run() error {
	// Phase A: move every source to a private temp name in the same
	// directory. After this all original source paths are vacant, which is
	// what makes cycles and chains expressible without touching files that
	// are not in the batch.
	for i, s := range e.steps {
		tmp, err := allocateBatchTemp(e.d.user.Fs, path.Dir(s.from), batchTempPrefix)
		if err != nil {
			e.rollbackStage(i)
			return fmt.Errorf("allocate staging name for %s: %w", s.from, err)
		}
		s.tmp = tmp

		// Drop cached thumbnails for the source before it moves, mirroring
		// the single-rename path (cache keys embed the real path).
		file, err := files.NewFileInfo(&files.FileOptions{
			Fs:         e.d.user.Fs,
			Path:       s.from,
			Modify:     e.d.user.Perm.Modify,
			Expand:     false,
			ReadHeader: false,
			Checker:    e.d,
		})
		if err != nil {
			e.rollbackStage(i)
			return fmt.Errorf("inspect source %s for cache invalidation: %w", s.from, err)
		}
		if err := delThumbs(e.ctx, e.cache, file); err != nil {
			e.rollbackStage(i)
			return fmt.Errorf("invalidate thumbnails for %s: %w", s.from, err)
		}

		if err := e.d.user.Fs.Rename(s.from, s.tmp); err != nil {
			e.rollbackStage(i)
			return fmt.Errorf("stage %s: %w", s.from, err)
		}
	}

	// Phase B: place each staged file at its final name through the normal
	// rename hook machinery, so before_rename/after_rename observe the
	// logical final pair (old virtual path -> new virtual path).
	for _, s := range e.steps {
		err := e.d.RunHook(func() error {
			return e.d.user.Fs.Rename(s.tmp, s.to)
		}, "rename", s.from, s.to, e.d.user)
		if err != nil {
			e.rollbackCommit()
			return fmt.Errorf("rename %s -> %s: %w", s.from, s.to, err)
		}
	}

	// Shares are path-indexed records; follow each renamed file to its final
	// name. Best effort, matching the delete handler's treatment of share
	// cleanup: a share-store problem is logged but does not undo a completed
	// filesystem commit (hooks have already fired).
	if mapping := batchShareMapping(e.steps); len(mapping) > 0 {
		if err := e.d.store.Share.RenamePaths(mapping, e.d.user.ID); err != nil {
			log.Printf("WARNING: failed to update share paths after batch rename: %v", err)
		}
	}

	return nil
}

// rollbackStage undoes phase A after a failure while staging step failedAt:
// steps before failedAt are already at their temp paths; the failed step and
// everything after it never moved.
func (e *batchRenameExecutor) rollbackStage(failedAt int) {
	var errs []error
	for j := failedAt - 1; j >= 0; j-- {
		s := e.steps[j]
		if s.tmp == "" {
			continue
		}
		if err := e.d.user.Fs.Rename(s.tmp, s.from); err != nil {
			errs = append(errs, fmt.Errorf("restore staged %s -> %s: %w", s.tmp, s.from, err))
		}
	}
	if len(errs) > 0 {
		log.Printf("ERROR: batch rename stage rollback incomplete: %v", errors.Join(errs...))
	}
}

// rollbackCommit undoes phase B after any step fails. It is
// reconciliation-based rather than order-dependent: for every step it finds
// where the content currently is (final destination, staging temp, or
// original path) and funnels it through a private staging name before
// restoring the original source. All original source paths are vacant once
// phase A has completed, so the final placement renames can never overwrite
// another batch file; the two funnel passes also make swap/cycle ordering
// irrelevant.
func (e *batchRenameExecutor) rollbackCommit() {
	var errs []error

	// Pass 1: anything sitting at a final destination is moved back to its
	// private staging path. This covers both a failed tmp->dst rename (the
	// destination simply does not exist) and a physical rename that
	// succeeded but whose after-hook failed.
	for _, s := range e.steps {
		if _, err := lstatBatch(e.d.user.Fs, s.to); err != nil {
			if !os.IsNotExist(err) {
				errs = append(errs, fmt.Errorf("rollback stat destination %s: %w", s.to, err))
			}
			continue
		}

		staging := s.tmp
		if _, err := lstatBatch(e.d.user.Fs, staging); err == nil {
			// Both destination and temp exist (unusual): use a fresh private
			// rollback temp rather than replacing the staging file.
			rb, allocErr := allocateBatchTemp(e.d.user.Fs, path.Dir(s.from), batchRollbackPrefix)
			if allocErr != nil {
				errs = append(errs, fmt.Errorf("allocate rollback temp for %s: %w", s.from, allocErr))
				continue
			}
			staging = rb
		}

		if err := e.d.user.Fs.Rename(s.to, staging); err != nil {
			errs = append(errs, fmt.Errorf("rollback move %s -> %s: %w", s.to, staging, err))
			continue
		}
		s.tmp = staging
	}

	// Pass 2: return every staged file to its original path.
	for _, s := range e.steps {
		if s.tmp == "" {
			continue
		}
		if _, err := lstatBatch(e.d.user.Fs, s.tmp); err != nil {
			if os.IsNotExist(err) {
				// Already home (or moved by an earlier recovery path).
				if _, srcErr := lstatBatch(e.d.user.Fs, s.from); srcErr == nil {
					continue
				}
				errs = append(errs, fmt.Errorf("rollback lost staged file for %s at %s", s.from, s.tmp))
				continue
			}
			errs = append(errs, fmt.Errorf("rollback stat staging %s: %w", s.tmp, err))
			continue
		}

		if exists, err := afero.Exists(e.d.user.Fs, s.from); err == nil && exists {
			// Never overwrite an entry that appeared out-of-band during the
			// commit window; leave the staged file in place and report.
			errs = append(errs, fmt.Errorf("rollback refused to overwrite existing %s", s.from))
			continue
		} else if err != nil {
			errs = append(errs, fmt.Errorf("rollback check source %s: %w", s.from, err))
			continue
		}

		if err := e.d.user.Fs.Rename(s.tmp, s.from); err != nil {
			errs = append(errs, fmt.Errorf("restore %s -> %s: %w", s.tmp, s.from, err))
		}
	}

	if len(errs) > 0 {
		log.Printf("ERROR: batch rename rollback reported %d problem(s): %v", len(errs), errors.Join(errs...))
	}
}

func batchShareMapping(steps []*batchStep) map[string]string {
	m := make(map[string]string, len(steps))
	for _, s := range steps {
		m[s.from] = s.to
	}
	return m
}

// allocateBatchTemp returns a non-existing unique path in dir using a random
// component plus nanosecond timestamp.
func allocateBatchTemp(fsys afero.Fs, dir, prefix string) (string, error) {
	var random [8]byte
	for attempt := 0; attempt < 16; attempt++ {
		if _, err := rand.Read(random[:]); err != nil {
			return "", err
		}
		name := path.Join(dir, fmt.Sprintf("%s%s-%d.tmp", prefix, hex.EncodeToString(random[:]), time.Now().UnixNano()))
		if _, err := lstatBatch(fsys, name); err != nil {
			if os.IsNotExist(err) {
				return name, nil
			}
			return "", err
		}
	}
	return "", fmt.Errorf("could not allocate a unique temporary name in %s", dir)
}
