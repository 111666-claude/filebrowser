package fbhttp

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/asdine/storm/v3"
	"github.com/spf13/afero"

	"github.com/filebrowser/filebrowser/v2/diskcache"
	"github.com/filebrowser/filebrowser/v2/rules"
	"github.com/filebrowser/filebrowser/v2/settings"
	"github.com/filebrowser/filebrowser/v2/share"
	"github.com/filebrowser/filebrowser/v2/storage"
	"github.com/filebrowser/filebrowser/v2/storage/bolt"
	"github.com/filebrowser/filebrowser/v2/users"
)

// batchTestEnv bundles the on-disk scope, authenticated storage and the hook
// event log used by the batch rename tests.
type batchTestEnv struct {
	t        *testing.T
	root     string
	scope    string
	st       *storage.Storage
	token    string
	perm     users.Permissions
	eventLog string
	hookPath string
	srv      *settings.Server
}

func newBatchTestEnv(t *testing.T, perm users.Permissions, enableHooks bool) *batchTestEnv {
	t.Helper()

	root := t.TempDir()
	scope := filepath.Join(root, "user")
	if err := os.MkdirAll(scope, 0o755); err != nil {
		t.Fatal(err)
	}

	// Hook script: logs every invocation as TRIGGER|FILE|DESTINATION and,
	// when BATCH_HOOK_FAIL_BASENAME is set, fails the before_rename hook of
	// the file whose basename matches (the "inject failure at step N" knob).
	hookPath := filepath.Join(root, "batch-hook.sh")
	eventLog := filepath.Join(root, "events.log")
	script := `#!/bin/sh
logfile="$1"
printf '%s|%s|%s\n' "$TRIGGER" "$FILE" "$DESTINATION" >> "$logfile"
fail="$BATCH_HOOK_FAIL_BASENAME"
if [ -n "$fail" ] && [ "$TRIGGER" = "before_rename" ]; then
	base="${FILE##*/}"
	if [ "$base" = "$fail" ]; then
		echo "injected hook failure for $base" >&2
		exit 1
	fi
fi
exit 0
`
	if err := os.WriteFile(hookPath, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	db, err := storm.Open(filepath.Join(t.TempDir(), "bolt.db"))
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })

	st, err := bolt.NewStorage(db)
	if err != nil {
		t.Fatalf("new storage: %v", err)
	}
	key := []byte("batch-rename-test-key")
	if err := st.Users.Save(&users.User{Username: "u", Password: "pw", Perm: perm}); err != nil {
		t.Fatalf("save user: %v", err)
	}
	settingsToSave := &settings.Settings{Key: key}
	if enableHooks {
		cmd := "'" + hookPath + "' '" + eventLog + "'"
		settingsToSave.Commands = map[string][]string{
			"before_rename": {cmd},
			"after_rename":  {cmd},
		}
	}
	if err := st.Settings.Save(settingsToSave); err != nil {
		t.Fatalf("save settings: %v", err)
	}
	// Mirror production: the user's filesystem is a scope-confining fs rooted
	// at the on-disk temp scope.
	st.Users = &customFSUser{
		Store: st.Users,
		fs:    afero.NewBasePathFs(afero.NewOsFs(), scope),
	}

	return &batchTestEnv{
		t:        t,
		root:     root,
		scope:    scope,
		st:       st,
		token:    signToken(t, perm, key),
		perm:     perm,
		eventLog: eventLog,
		hookPath: hookPath,
		srv:      &settings.Server{EnableExec: enableHooks},
	}
}

func (e *batchTestEnv) writeFile(name, content string) {
	e.t.Helper()
	if err := os.WriteFile(filepath.Join(e.scope, name), []byte(content), 0o644); err != nil {
		e.t.Fatal(err)
	}
}

func (e *batchTestEnv) readFile(name string) string {
	e.t.Helper()
	data, err := os.ReadFile(filepath.Join(e.scope, name))
	if err != nil {
		e.t.Fatalf("read %s: %v", name, err)
	}
	return string(data)
}

func (e *batchTestEnv) exists(name string) bool {
	_, err := os.Stat(filepath.Join(e.scope, name))
	return err == nil
}

func (e *batchTestEnv) leftoverTempNames() []string {
	e.t.Helper()
	entries, err := os.ReadDir(e.scope)
	if err != nil {
		e.t.Fatal(err)
	}
	var leftovers []string
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), ".fb-batch-rename-") ||
			strings.HasPrefix(entry.Name(), ".fb-batch-rollback-") {
			leftovers = append(leftovers, entry.Name())
		}
	}
	return leftovers
}

func (e *batchTestEnv) eventLines() []string {
	e.t.Helper()
	data, err := os.ReadFile(e.eventLog)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		e.t.Fatalf("read event log: %v", err)
	}
	lines := strings.Split(strings.TrimSpace(string(data)), "\n")
	if len(lines) == 1 && lines[0] == "" {
		return nil
	}
	return lines
}

// batchPost performs a JSON POST against the given handler through the same
// handle wrapper the production routes use.
func batchPost(t *testing.T, h http.Handler, token, path string, body any) *httptest.ResponseRecorder {
	t.Helper()
	var buf bytes.Buffer
	if err := json.NewEncoder(&buf).Encode(body); err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodPost, path, &buf)
	req.Header.Set("X-Auth", token)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func batchPreviewHandler(st *storage.Storage, srv *settings.Server) http.Handler {
	return handle(batchRenamePreviewHandler(), "", st, srv)
}

func batchCommitHandler(st *storage.Storage, srv *settings.Server) http.Handler {
	return handle(batchRenameCommitHandler(diskcache.NewNoOp()), "", st, srv)
}

func decodeBatchPlan(t *testing.T, rec *httptest.ResponseRecorder) BatchRenamePlan {
	t.Helper()
	var plan BatchRenamePlan
	if err := json.Unmarshal(rec.Body.Bytes(), &plan); err != nil {
		t.Fatalf("decode plan (status %d, body %q): %v", rec.Code, rec.Body.String(), err)
	}
	return plan
}

// itemsFromPlan echoes the preview rows (with identities) back as a commit
// request body.
func itemsFromPlan(plan BatchRenamePlan) []BatchRenameItem {
	items := make([]BatchRenameItem, 0, len(plan.Rows))
	for _, row := range plan.Rows {
		items = append(items, BatchRenameItem{From: row.From, To: row.To, Identity: row.Identity})
	}
	return items
}

func renamePerm() users.Permissions {
	return users.Permissions{Create: true, Modify: true, Download: true, Rename: true}
}

// TestBatchRenameThreeFileSwap exercises a full three-file cycle
// (A->B, B->C, C->A): contents must rotate with the names, hook events must
// report the final logical pairs in order, and share records must follow the
// files to their final paths.
func TestBatchRenameThreeFileSwap(t *testing.T) {
	env := newBatchTestEnv(t, renamePerm(), true)
	env.writeFile("a.txt", "CONTENT-A")
	env.writeFile("b.txt", "CONTENT-B")
	env.writeFile("c.txt", "CONTENT-C")

	// Shares on all three paths exercise the cycle-safe share rewrite.
	for _, l := range []*share.Link{
		{Hash: "share-a", Path: "/a.txt", UserID: 1},
		{Hash: "share-b", Path: "/b.txt", UserID: 1},
		{Hash: "share-c", Path: "/c.txt", UserID: 1},
	} {
		if err := env.st.Share.Save(l); err != nil {
			t.Fatalf("save share %s: %v", l.Hash, err)
		}
	}

	reqBody := BatchRenameRequest{
		Dir: "/",
		Items: []BatchRenameItem{
			{From: "/a.txt", To: "/b.txt"},
			{From: "/b.txt", To: "/c.txt"},
			{From: "/c.txt", To: "/a.txt"},
		},
	}

	rec := batchPost(t, batchPreviewHandler(env.st, env.srv), env.token,
		"/api/resources/batch-rename/preview", reqBody)
	if rec.Code != http.StatusOK {
		t.Fatalf("preview status = %d body=%q", rec.Code, rec.Body.String())
	}
	plan := decodeBatchPlan(t, rec)
	if !plan.Ready || plan.Actionable != 3 {
		t.Fatalf("preview not ready: %+v", plan)
	}
	for i, row := range plan.Rows {
		if row.State != "ready" || len(row.Issues) != 0 {
			t.Fatalf("row %d not ready: %+v issues=%+v", i, row, row.Issues)
		}
		if row.Identity == nil || row.Identity.Ino == 0 {
			t.Fatalf("row %d missing unix identity: %+v", i, row.Identity)
		}
	}

	commitBody := BatchRenameRequest{Dir: plan.Dir, Items: itemsFromPlan(plan)}
	rec = batchPost(t, batchCommitHandler(env.st, env.srv), env.token,
		"/api/resources/batch-rename/commit", commitBody)
	if rec.Code != http.StatusOK {
		t.Fatalf("commit status = %d body=%q", rec.Code, rec.Body.String())
	}
	var committed BatchRenameCommitResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &committed); err != nil || !committed.OK || committed.Renamed != 3 {
		t.Fatalf("bad commit response: %s err=%v", rec.Body.String(), err)
	}

	// Contents rotated exactly with the requested cycle.
	if got := env.readFile("a.txt"); got != "CONTENT-C" {
		t.Errorf("a.txt content = %q, want CONTENT-C", got)
	}
	if got := env.readFile("b.txt"); got != "CONTENT-A" {
		t.Errorf("b.txt content = %q, want CONTENT-A", got)
	}
	if got := env.readFile("c.txt"); got != "CONTENT-B" {
		t.Errorf("c.txt content = %q, want CONTENT-B", got)
	}
	if leftovers := env.leftoverTempNames(); len(leftovers) != 0 {
		t.Errorf("temporary staging files left behind: %v", leftovers)
	}

	// Shares follow each file to its final name (mapping per row).
	wantSharePath := map[string]string{
		"share-a": "/b.txt", // A's content now lives at b.txt
		"share-b": "/c.txt", // B's content now lives at c.txt
		"share-c": "/a.txt", // C's content now lives at a.txt
	}
	for hash, wantPath := range wantSharePath {
		link, err := env.st.Share.GetByHash(hash)
		if err != nil {
			t.Fatalf("get share %s: %v", hash, err)
		}
		if link.Path != wantPath {
			t.Errorf("share %s path = %q, want %q", hash, link.Path, wantPath)
		}
	}

	// Hook events reflect the final logical pairs, in plan order.
	lines := env.eventLines()
	wantEvents := []string{
		"before_rename|" + filepath.Join(env.scope, "a.txt") + "|" + filepath.Join(env.scope, "b.txt"),
		"after_rename|" + filepath.Join(env.scope, "a.txt") + "|" + filepath.Join(env.scope, "b.txt"),
		"before_rename|" + filepath.Join(env.scope, "b.txt") + "|" + filepath.Join(env.scope, "c.txt"),
		"after_rename|" + filepath.Join(env.scope, "b.txt") + "|" + filepath.Join(env.scope, "c.txt"),
		"before_rename|" + filepath.Join(env.scope, "c.txt") + "|" + filepath.Join(env.scope, "a.txt"),
		"after_rename|" + filepath.Join(env.scope, "c.txt") + "|" + filepath.Join(env.scope, "a.txt"),
	}
	if strings.Join(lines, "\n") != strings.Join(wantEvents, "\n") {
		t.Fatalf("hook event sequence mismatch.\ngot:\n%s\nwant:\n%s", strings.Join(lines, "\n"), strings.Join(wantEvents, "\n"))
	}
}

// TestBatchRenameTwoFileSwap covers the headline A->B / B->A interchange
// with no third file: neither destination may block the swap and the two
// contents must exchange names intact.
func TestBatchRenameTwoFileSwap(t *testing.T) {
	env := newBatchTestEnv(t, renamePerm(), true)
	env.writeFile("a.pdf", "SCAN-A-BYTES")
	env.writeFile("b.pdf", "SCAN-B-BYTES")
	if err := env.st.Share.Save(&share.Link{Hash: "sa", Path: "/a.pdf", UserID: 1}); err != nil {
		t.Fatal(err)
	}
	if err := env.st.Share.Save(&share.Link{Hash: "sb", Path: "/b.pdf", UserID: 1}); err != nil {
		t.Fatal(err)
	}

	body := BatchRenameRequest{Dir: "/", Items: []BatchRenameItem{
		{From: "/a.pdf", To: "/b.pdf"},
		{From: "/b.pdf", To: "/a.pdf"},
	}}
	rec := batchPost(t, batchPreviewHandler(env.st, env.srv), env.token,
		"/api/resources/batch-rename/preview", body)
	if rec.Code != http.StatusOK {
		t.Fatalf("preview: %d %s", rec.Code, rec.Body.String())
	}
	plan := decodeBatchPlan(t, rec)
	if !plan.Ready {
		t.Fatalf("swap preview should be ready: %+v", plan.Rows)
	}

	rec = batchPost(t, batchCommitHandler(env.st, env.srv), env.token,
		"/api/resources/batch-rename/commit", BatchRenameRequest{Dir: plan.Dir, Items: itemsFromPlan(plan)})
	if rec.Code != http.StatusOK {
		t.Fatalf("commit: %d %s", rec.Code, rec.Body.String())
	}

	if got := env.readFile("a.pdf"); got != "SCAN-B-BYTES" {
		t.Errorf("a.pdf = %q, want SCAN-B-BYTES", got)
	}
	if got := env.readFile("b.pdf"); got != "SCAN-A-BYTES" {
		t.Errorf("b.pdf = %q, want SCAN-A-BYTES", got)
	}
	if l, _ := env.st.Share.GetByHash("sa"); l.Path != "/b.pdf" {
		t.Errorf("share sa path = %q, want /b.pdf", l.Path)
	}
	if l, _ := env.st.Share.GetByHash("sb"); l.Path != "/a.pdf" {
		t.Errorf("share sb path = %q, want /a.pdf", l.Path)
	}
	if leftovers := env.leftoverTempNames(); len(leftovers) != 0 {
		t.Errorf("leftover temps: %v", leftovers)
	}
}

// TestBatchRenamePreviewListsIssues exercises every preview problem class and
// proves a blocked plan is rejected at commit without touching files.
func TestBatchRenamePreviewListsIssues(t *testing.T) {
	env := newBatchTestEnv(t, renamePerm(), false)
	env.writeFile("a.txt", "A")
	env.writeFile("b.txt", "B")
	env.writeFile("keep.txt", "KEEP")
	if err := os.MkdirAll(filepath.Join(env.scope, "adir"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("a.txt", filepath.Join(env.scope, "link.txt")); err != nil {
		t.Skipf("symlinks unsupported: %v", err)
	}

	// 1. Target conflict: keep.txt exists and is not in the batch.
	body := BatchRenameRequest{Dir: "/", Items: []BatchRenameItem{
		{From: "/a.txt", To: "/keep.txt"},
	}}
	rec := batchPost(t, batchPreviewHandler(env.st, env.srv), env.token,
		"/api/resources/batch-rename/preview", body)
	plan := decodeBatchPlan(t, rec)
	if plan.Ready {
		t.Fatal("expected target-conflict plan not ready")
	}
	if !rowHasCode(plan.Rows[0], issueTargetConflict) {
		t.Fatalf("expected target_conflict issue, got %+v", plan.Rows[0].Issues)
	}
	// Commit must refuse with 409 and leave both files untouched.
	rec = batchPost(t, batchCommitHandler(env.st, env.srv), env.token,
		"/api/resources/batch-rename/commit", BatchRenameRequest{Dir: plan.Dir, Items: itemsFromPlan(plan)})
	if rec.Code != http.StatusConflict {
		t.Fatalf("blocked commit status = %d, want 409; body=%q", rec.Code, rec.Body.String())
	}
	if got := env.readFile("keep.txt"); got != "KEEP" {
		t.Errorf("keep.txt mutated to %q", got)
	}
	if got := env.readFile("a.txt"); got != "A" {
		t.Errorf("a.txt mutated to %q", got)
	}

	// 2. Duplicate sources.
	body = BatchRenameRequest{Dir: "/", Items: []BatchRenameItem{
		{From: "/a.txt", To: "/x1.txt"},
		{From: "/a.txt", To: "/x2.txt"},
	}}
	plan = decodeBatchPlan(t, batchPost(t, batchPreviewHandler(env.st, env.srv), env.token,
		"/api/resources/batch-rename/preview", body))
	if plan.Ready || !rowHasCode(plan.Rows[0], issueDuplicateSource) || !rowHasCode(plan.Rows[1], issueDuplicateSource) {
		t.Fatalf("expected duplicate_source on both rows: %+v", plan.Rows)
	}

	// 3. Duplicate targets.
	body = BatchRenameRequest{Dir: "/", Items: []BatchRenameItem{
		{From: "/a.txt", To: "/dup.txt"},
		{From: "/b.txt", To: "/dup.txt"},
	}}
	plan = decodeBatchPlan(t, batchPost(t, batchPreviewHandler(env.st, env.srv), env.token,
		"/api/resources/batch-rename/preview", body))
	if plan.Ready || !rowHasCode(plan.Rows[0], issueDuplicateTarget) || !rowHasCode(plan.Rows[1], issueDuplicateTarget) {
		t.Fatalf("expected duplicate_target on both rows: %+v", plan.Rows)
	}

	// 4. Non-regular sources: a directory and a symlink.
	body = BatchRenameRequest{Dir: "/", Items: []BatchRenameItem{
		{From: "/adir", To: "/adir2"},
		{From: "/link.txt", To: "/link2.txt"},
	}}
	plan = decodeBatchPlan(t, batchPost(t, batchPreviewHandler(env.st, env.srv), env.token,
		"/api/resources/batch-rename/preview", body))
	if plan.Ready {
		t.Fatal("directory/symlink batch must not be ready")
	}
	if !rowHasCode(plan.Rows[0], issueSourceNotRegular) {
		t.Errorf("directory row issues = %+v", plan.Rows[0].Issues)
	}
	if !rowHasCode(plan.Rows[1], issueSourceNotRegular) {
		t.Errorf("symlink row issues = %+v", plan.Rows[1].Issues)
	}

	// 5. Same-directory constraint: source in root, target in a subdirectory.
	body = BatchRenameRequest{Dir: "/", Items: []BatchRenameItem{
		{From: "/a.txt", To: "/adir/a-renamed.txt"},
	}}
	plan = decodeBatchPlan(t, batchPost(t, batchPreviewHandler(env.st, env.srv), env.token,
		"/api/resources/batch-rename/preview", body))
	if plan.Ready || !rowHasCode(plan.Rows[0], issueOutsideDirectory) {
		t.Fatalf("expected outside_directory: %+v", plan.Rows[0].Issues)
	}

	// 6. Missing source.
	body = BatchRenameRequest{Dir: "/", Items: []BatchRenameItem{
		{From: "/gone.txt", To: "/gone-new.txt"},
	}}
	plan = decodeBatchPlan(t, batchPost(t, batchPreviewHandler(env.st, env.srv), env.token,
		"/api/resources/batch-rename/preview", body))
	if plan.Ready || !rowHasCode(plan.Rows[0], issueSourceMissing) {
		t.Fatalf("expected source_missing: %+v", plan.Rows[0].Issues)
	}

	// 7. Empty body / too many items are 400.
	rec = batchPost(t, batchPreviewHandler(env.st, env.srv), env.token,
		"/api/resources/batch-rename/preview", BatchRenameRequest{})
	if rec.Code != http.StatusBadRequest {
		t.Errorf("empty batch status = %d, want 400", rec.Code)
	}
}

// TestBatchRenamePermissionAndRules covers the Rename permission gate and
// path rules evaluated at preview time.
func TestBatchRenamePermissionAndRules(t *testing.T) {
	// User without the Rename permission.
	noRename := newBatchTestEnv(t, users.Permissions{Create: true, Download: true}, false)
	noRename.writeFile("a.txt", "A")
	body := BatchRenameRequest{Dir: "/", Items: []BatchRenameItem{{From: "/a.txt", To: "/b.txt"}}}
	rec := batchPost(t, batchPreviewHandler(noRename.st, noRename.srv), noRename.token,
		"/api/resources/batch-rename/preview", body)
	if rec.Code != http.StatusForbidden {
		t.Errorf("no-rename preview status = %d, want 403 body=%q", rec.Code, rec.Body.String())
	}
	rec = batchPost(t, batchCommitHandler(noRename.st, noRename.srv), noRename.token,
		"/api/resources/batch-rename/commit", body)
	if rec.Code != http.StatusForbidden {
		t.Errorf("no-rename commit status = %d, want 403", rec.Code)
	}
	if !noRename.exists("a.txt") || noRename.exists("b.txt") {
		t.Errorf("files changed despite missing Rename permission: a=%v b=%v", noRename.exists("a.txt"), noRename.exists("b.txt"))
	}

	// A global deny rule matching the source path makes the preview report a
	// permission issue and the commit refuse.
	env := newBatchTestEnv(t, renamePerm(), false)
	env.writeFile("a.txt", "A")
	if err := env.st.Settings.Save(&settings.Settings{
		Key:   []byte("batch-rename-test-key"),
		Rules: []rules.Rule{{Path: "/a.txt", Allow: false}},
	}); err != nil {
		t.Fatal(err)
	}
	ruleBody := BatchRenameRequest{Dir: "/", Items: []BatchRenameItem{{From: "/a.txt", To: "/b.txt"}}}
	rec = batchPost(t, batchPreviewHandler(env.st, env.srv), env.token,
		"/api/resources/batch-rename/preview", ruleBody)
	if rec.Code != http.StatusOK {
		t.Fatalf("rule preview status = %d body=%q", rec.Code, rec.Body.String())
	}
	plan := decodeBatchPlan(t, rec)
	if plan.Ready || !rowHasCode(plan.Rows[0], issuePermissionDenied) {
		t.Fatalf("expected permission_denied from rule, got %+v", plan.Rows[0].Issues)
	}
	rec = batchPost(t, batchCommitHandler(env.st, env.srv), env.token,
		"/api/resources/batch-rename/commit",
		BatchRenameRequest{Dir: plan.Dir, Items: itemsFromPlan(plan)})
	if rec.Code != http.StatusConflict {
		t.Errorf("rule-blocked commit status = %d, want 409", rec.Code)
	}
	if !env.exists("a.txt") || env.exists("b.txt") {
		t.Errorf("rule-denied batch changed files: a=%v b=%v", env.exists("a.txt"), env.exists("b.txt"))
	}
}

// TestBatchRenameExternalChangeAfterPreview verifies the confirm-time
// re-verification: an out-of-band rename (or a newly appeared target) after
// preview makes commit fail with 409 and execute nothing.
func TestBatchRenameExternalChangeAfterPreview(t *testing.T) {
	t.Run("source renamed externally", func(t *testing.T) {
		env := newBatchTestEnv(t, renamePerm(), true)
		env.writeFile("a.txt", "AAA")
		env.writeFile("b.txt", "BBB")

		body := BatchRenameRequest{Dir: "/", Items: []BatchRenameItem{
			{From: "/a.txt", To: "/b.txt"},
			{From: "/b.txt", To: "/a.txt"},
		}}
		rec := batchPost(t, batchPreviewHandler(env.st, env.srv), env.token,
			"/api/resources/batch-rename/preview", body)
		plan := decodeBatchPlan(t, rec)
		if !plan.Ready {
			t.Fatalf("initial preview should be ready: %+v", plan.Rows)
		}

		// External actor renames a.txt away between preview and confirm.
		if err := os.Rename(filepath.Join(env.scope, "a.txt"), filepath.Join(env.root, "external-a.txt")); err != nil {
			t.Fatal(err)
		}

		rec = batchPost(t, batchCommitHandler(env.st, env.srv), env.token,
			"/api/resources/batch-rename/commit",
			BatchRenameRequest{Dir: plan.Dir, Items: itemsFromPlan(plan)})
		if rec.Code != http.StatusConflict {
			t.Fatalf("commit after external rename status = %d, want 409 body=%q", rec.Code, rec.Body.String())
		}
		fresh := decodeBatchPlan(t, rec)
		if fresh.Ready || !rowHasCode(fresh.Rows[0], issueSourceMissing) {
			t.Fatalf("expected source_missing on row 0: %+v", fresh.Rows)
		}

		// Nothing in the batch executed: no hook events, b.txt untouched and
		// the externally moved file keeps its content.
		if lines := env.eventLines(); len(lines) != 0 {
			t.Errorf("hooks must not run after a rejected re-validation, got events: %v", lines)
		}
		if got := env.readFile("b.txt"); got != "BBB" {
			t.Errorf("b.txt content = %q, want BBB", got)
		}
		data, err := os.ReadFile(filepath.Join(env.root, "external-a.txt"))
		if err != nil || string(data) != "AAA" {
			t.Errorf("external-a.txt content = %q err=%v", string(data), err)
		}
		if leftovers := env.leftoverTempNames(); len(leftovers) != 0 {
			t.Errorf("temp files after rejected commit: %v", leftovers)
		}
	})

	t.Run("target created externally", func(t *testing.T) {
		env := newBatchTestEnv(t, renamePerm(), false)
		env.writeFile("c.txt", "CCC")

		body := BatchRenameRequest{Dir: "/", Items: []BatchRenameItem{
			{From: "/c.txt", To: "/new-name.txt"},
		}}
		plan := decodeBatchPlan(t, batchPost(t, batchPreviewHandler(env.st, env.srv), env.token,
			"/api/resources/batch-rename/preview", body))
		if !plan.Ready {
			t.Fatalf("preview should be ready: %+v", plan.Rows[0].Issues)
		}
		// Someone creates the planned target out of band.
		if err := os.WriteFile(filepath.Join(env.scope, "new-name.txt"), []byte("INTRUDER"), 0o644); err != nil {
			t.Fatal(err)
		}

		rec := batchPost(t, batchCommitHandler(env.st, env.srv), env.token,
			"/api/resources/batch-rename/commit",
			BatchRenameRequest{Dir: plan.Dir, Items: itemsFromPlan(plan)})
		if rec.Code != http.StatusConflict {
			t.Fatalf("status = %d want 409", rec.Code)
		}
		fresh := decodeBatchPlan(t, rec)
		if !rowHasCode(fresh.Rows[0], issueTargetConflict) {
			t.Fatalf("expected target_conflict: %+v", fresh.Rows[0].Issues)
		}
		if got := env.readFile("c.txt"); got != "CCC" {
			t.Errorf("source c.txt mutated: %q", got)
		}
		if got := env.readFile("new-name.txt"); got != "INTRUDER" {
			t.Errorf("external target overwritten: %q", got)
		}
	})

	t.Run("source replaced with a different file", func(t *testing.T) {
		env := newBatchTestEnv(t, renamePerm(), false)
		env.writeFile("d.txt", "ORIGINAL-CONTENT")

		body := BatchRenameRequest{Dir: "/", Items: []BatchRenameItem{
			{From: "/d.txt", To: "/d-renamed.txt"},
		}}
		plan := decodeBatchPlan(t, batchPost(t, batchPreviewHandler(env.st, env.srv), env.token,
			"/api/resources/batch-rename/preview", body))
		if !plan.Ready {
			t.Fatalf("preview should be ready")
		}
		// Replace the source path with a different file (different content and
		// identity).
		if err := os.Remove(filepath.Join(env.scope, "d.txt")); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(env.scope, "d.txt"), []byte("REPLACED-WITH-DIFFERENT-LENGTH"), 0o644); err != nil {
			t.Fatal(err)
		}
		rec := batchPost(t, batchCommitHandler(env.st, env.srv), env.token,
			"/api/resources/batch-rename/commit",
			BatchRenameRequest{Dir: plan.Dir, Items: itemsFromPlan(plan)})
		if rec.Code != http.StatusConflict {
			t.Fatalf("status = %d want 409 body=%q", rec.Code, rec.Body.String())
		}
		fresh := decodeBatchPlan(t, rec)
		if !rowHasCode(fresh.Rows[0], issueIdentityMismatch) {
			t.Fatalf("expected identity_mismatch: %+v", fresh.Rows[0].Issues)
		}
		if env.exists("d-renamed.txt") {
			t.Fatal("commit must not rename a replaced source")
		}
	})
}

// TestBatchRenameSecondStepFailureRollback injects a failing before_rename
// hook on the second step of a three-file cycle. The executor must roll every
// file back to its original path with contents intact, and the event log must
// show exactly the attempts made before the failure.
func TestBatchRenameSecondStepFailureRollback(t *testing.T) {
	t.Setenv("BATCH_HOOK_FAIL_BASENAME", "b.txt")

	env := newBatchTestEnv(t, renamePerm(), true)
	env.writeFile("a.txt", "CONTENT-A")
	env.writeFile("b.txt", "CONTENT-B")
	env.writeFile("c.txt", "CONTENT-C")

	body := BatchRenameRequest{Dir: "/", Items: []BatchRenameItem{
		{From: "/a.txt", To: "/b.txt"},
		{From: "/b.txt", To: "/c.txt"},
		{From: "/c.txt", To: "/a.txt"},
	}}
	plan := decodeBatchPlan(t, batchPost(t, batchPreviewHandler(env.st, env.srv), env.token,
		"/api/resources/batch-rename/preview", body))
	if !plan.Ready {
		t.Fatalf("preview should be ready: %+v", plan.Rows)
	}

	rec := batchPost(t, batchCommitHandler(env.st, env.srv), env.token,
		"/api/resources/batch-rename/commit",
		BatchRenameRequest{Dir: plan.Dir, Items: itemsFromPlan(plan)})
	if rec.Code < 500 {
		t.Fatalf("injected hook failure should surface as 5xx, got %d body=%q", rec.Code, rec.Body.String())
	}

	// All original paths restored with original contents.
	for name, want := range map[string]string{
		"a.txt": "CONTENT-A",
		"b.txt": "CONTENT-B",
		"c.txt": "CONTENT-C",
	} {
		if got := env.readFile(name); got != want {
			t.Errorf("after rollback %s = %q, want %q", name, got, want)
		}
	}
	// The final names from the aborted cycle must not exist as renamed files
	// with swapped content (b.txt/a.txt etc. are the originals above).
	if leftovers := env.leftoverTempNames(); len(leftovers) != 0 {
		t.Errorf("rollback left temp files: %v", leftovers)
	}

	// Events: step 1 completed fully (before+after); step 2's before hook
	// logged then failed; nothing for step 3 and no after for step 2.
	lines := env.eventLines()
	want := []string{
		"before_rename|" + filepath.Join(env.scope, "a.txt") + "|" + filepath.Join(env.scope, "b.txt"),
		"after_rename|" + filepath.Join(env.scope, "a.txt") + "|" + filepath.Join(env.scope, "b.txt"),
		"before_rename|" + filepath.Join(env.scope, "b.txt") + "|" + filepath.Join(env.scope, "c.txt"),
	}
	if strings.Join(lines, "\n") != strings.Join(want, "\n") {
		t.Fatalf("event sequence after injected failure mismatch.\ngot:\n%q\nwant:\n%q", lines, want)
	}
}

func rowHasCode(row BatchRenameRow, code string) bool {
	for _, issue := range row.Issues {
		if issue.Code == code {
			return true
		}
	}
	return false
}
