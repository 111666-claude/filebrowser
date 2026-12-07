package fbhttp

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"testing/fstest"
	"time"

	"github.com/asdine/storm/v3"
	"github.com/golang-jwt/jwt/v5"

	"github.com/filebrowser/filebrowser/v2/diskcache"
	"github.com/filebrowser/filebrowser/v2/rulepolicy"
	"github.com/filebrowser/filebrowser/v2/rules"
	"github.com/filebrowser/filebrowser/v2/settings"
	"github.com/filebrowser/filebrowser/v2/share"
	"github.com/filebrowser/filebrowser/v2/storage"
	"github.com/filebrowser/filebrowser/v2/storage/bolt"
	"github.com/filebrowser/filebrowser/v2/users"
)

// rulesE2EFixture is the shared harness for the draft-preview/publish
// verification: one administrator with their own scope and two ordinary
// users (alice with full rights, bob download-only) with disjoint scopes,
// nested deny rules already live at version 1.
type rulesE2EFixture struct {
	t      *testing.T
	root   string
	key    []byte
	st     *storage.Storage
	srv    *settings.Server
	admin  *users.User
	alice  *users.User
	bob    *users.User
	scopes map[uint]string
}

// rulesOldRules is the live v1 rule set: an allow on /projects with a nested
// deny on /projects/secret (last match wins for the secret subtree).
func rulesOldRules() []rules.Rule {
	return []rules.Rule{
		{Path: "/projects", Allow: true},
		{Path: "/projects/secret", Allow: false},
	}
}

// rulesNewRules is the candidate v2 set used by the cross-check scenario:
//   - explicit root allow;
//   - the nested /projects -> /projects/secret deny stays;
//   - the exact marker file under the denied directory is re-allowed (a deeper
//     rule wins by ordering, exercising nested precedence in the table);
//   - a brand-new nested deny on /archive (directory prefix) revokes a whole
//     previously reachable tree for both users.
func rulesNewRules() []rules.Rule {
	return []rules.Rule{
		{Path: "/", Allow: true},
		{Path: "/projects", Allow: true},
		{Path: "/projects/secret", Allow: false},
		{Path: "/projects/secret/marker.txt", Allow: true},
		{Path: "/archive", Allow: false},
	}
}

func rulesRepresentativePaths() []string {
	return []string{
		"/",
		"/projects",
		"/projects/public.txt",
		"/projects/secret",
		"/projects/secret/marker.txt",
		"/projects/secret/inner/deep.txt",
		"/archive",
		"/archive/old.txt",
		"/archive/inside/deep.txt",
		"/clean/file.txt",
	}
}

func newRulesE2EFixture(t *testing.T) *rulesE2EFixture {
	t.Helper()

	root := t.TempDir()
	layout := []string{
		"admin-home/manage",
		"users/alice/projects/secret/inner",
		"users/alice/archive/inside",
		"users/alice/clean",
		"users/bob/projects/secret/inner",
		"users/bob/archive/inside",
		"users/bob/clean",
	}
	for _, d := range layout {
		if err := os.MkdirAll(filepath.Join(root, d), 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", d, err)
		}
	}
	files := map[string]string{
		"admin-home/manage/admin-notes.txt":          "ADMIN-MANAGE-PATH",
		"users/alice/projects/public.txt":            "alice public",
		"users/alice/projects/secret/marker.txt":     "alice secret marker",
		"users/alice/projects/secret/inner/deep.txt": "alice secret deep",
		"users/alice/archive/old.txt":                "alice archive old",
		"users/alice/archive/inside/deep.txt":        "alice archive deep",
		"users/alice/clean/file.txt":                 "alice clean",
		"users/bob/projects/public.txt":              "bob public",
		"users/bob/projects/secret/marker.txt":       "bob secret marker",
		"users/bob/projects/secret/inner/deep.txt":   "bob secret deep",
		"users/bob/archive/old.txt":                  "bob archive old",
		"users/bob/archive/inside/deep.txt":          "bob archive deep",
		"users/bob/clean/file.txt":                   "bob clean",
	}
	for rel, content := range files {
		if err := os.WriteFile(filepath.Join(root, rel), []byte(content), 0o644); err != nil {
			t.Fatalf("write %s: %v", rel, err)
		}
	}

	db, err := storm.Open(filepath.Join(t.TempDir(), "fb.db"))
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })

	st, err := bolt.NewStorage(db)
	if err != nil {
		t.Fatalf("new storage: %v", err)
	}

	key := []byte("rules-e2e-signing-key")
	mustSaveUser := func(u *users.User) {
		t.Helper()
		if err := st.Users.Save(u); err != nil {
			t.Fatalf("save user %s: %v", u.Username, err)
		}
	}
	mustSaveUser(&users.User{
		Username: "admin", Password: "pw", Scope: "admin-home",
		Perm: users.Permissions{Admin: true, Execute: true, Create: true, Rename: true, Modify: true, Delete: true, Share: true, Download: true},
	})
	mustSaveUser(&users.User{
		Username: "alice", Password: "pw", Scope: "users/alice",
		Perm: users.Permissions{Create: true, Rename: true, Modify: true, Delete: true, Share: true, Download: true},
	})
	mustSaveUser(&users.User{
		Username: "bob", Password: "pw", Scope: "users/bob",
		// bob can read/download but has no mutating permission at all: the diff
		// table's modify column must stay false for him regardless of rules.
		Perm: users.Permissions{Download: true},
	})

	if err := st.Settings.Save(&settings.Settings{
		Key:              key,
		Rules:            rulesOldRules(),
		RulesVersion:     1,
		RulesPublishedAt: time.Now().Unix(),
	}); err != nil {
		t.Fatalf("save settings: %v", err)
	}

	admin, err := st.Users.Get(root, false, "admin")
	if err != nil {
		t.Fatalf("get admin: %v", err)
	}
	alice, err := st.Users.Get(root, false, "alice")
	if err != nil {
		t.Fatalf("get alice: %v", err)
	}
	bob, err := st.Users.Get(root, false, "bob")
	if err != nil {
		t.Fatalf("get bob: %v", err)
	}

	return &rulesE2EFixture{
		t:     t,
		root:  root,
		key:   key,
		st:    st,
		srv:   &settings.Server{Root: root},
		admin: admin,
		alice: alice,
		bob:   bob,
		scopes: map[uint]string{
			admin.ID: filepath.Join(root, "admin-home"),
			alice.ID: filepath.Join(root, "users", "alice"),
			bob.ID:   filepath.Join(root, "users", "bob"),
		},
	}
}

func (f *rulesE2EFixture) tokenFor(u *users.User) string {
	f.t.Helper()
	claims := &authToken{
		User: userInfo{ID: u.ID, Username: u.Username, Perm: u.Perm},
		RegisteredClaims: jwt.RegisteredClaims{
			IssuedAt:  jwt.NewNumericDate(time.Now().Add(-time.Minute)),
			ExpiresAt: jwt.NewNumericDate(time.Now().Add(time.Hour)),
		},
	}
	signed, err := jwt.NewWithClaims(jwt.SigningMethodHS256, claims).SignedString(f.key)
	if err != nil {
		f.t.Fatalf("sign token: %v", err)
	}
	return signed
}

// serve runs h through the production-style handle wrapper (settings reload,
// auth, status writing) and returns the recorder.
func (f *rulesE2EFixture) serve(h handleFunc, method, target, token string, body any) *httptest.ResponseRecorder {
	f.t.Helper()
	var reader io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			f.t.Fatalf("marshal body: %v", err)
		}
		reader = bytes.NewReader(raw)
	}
	req := httptest.NewRequest(method, target, reader)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if token != "" {
		req.Header.Set("X-Auth", token)
	}
	rec := httptest.NewRecorder()
	handle(h, "", f.st, f.srv).ServeHTTP(rec, req)
	return rec
}

func (f *rulesE2EFixture) decode(rec *httptest.ResponseRecorder, dst any) {
	f.t.Helper()
	if err := json.Unmarshal(rec.Body.Bytes(), dst); err != nil {
		f.t.Fatalf("decode response %q: %v", rec.Body.String(), err)
	}
}

func (f *rulesE2EFixture) preview(body map[string]any, token string) *httptest.ResponseRecorder {
	return f.serve(rulesPreviewHandler, http.MethodPost, "/api/settings/rules/preview", token, body)
}

func (f *rulesE2EFixture) publish(body map[string]any, token string) *httptest.ResponseRecorder {
	return f.serve(rulesPublishHandler, http.MethodPost, "/api/settings/rules/publish", token, body)
}

func (f *rulesE2EFixture) rulesState(token string) rulesStateResponse {
	rec := f.serve(rulesStateHandler, http.MethodGet, "/api/settings/rules", token, nil)
	if rec.Code != http.StatusOK {
		f.t.Fatalf("GET rules state = %d body=%q", rec.Code, rec.Body.String())
	}
	var state rulesStateResponse
	f.decode(rec, &state)
	return state
}

// httpStatus probes the real resource/raw/put handlers exactly as the frontend
// would, using the stored user identity behind the signed token.
func (f *rulesE2EFixture) resourceStatus(token, p string) int {
	return f.serve(resourceGetHandler, http.MethodGet, p, token, nil).Code
}

func (f *rulesE2EFixture) rawStatus(token, p string) int {
	return f.serve(rawHandler, http.MethodGet, p, token, nil).Code
}

func (f *rulesE2EFixture) putStatus(token, p, content string) int {
	req := httptest.NewRequest(http.MethodPut, p, strings.NewReader(content))
	req.Header.Set("X-Auth", token)
	rec := httptest.NewRecorder()
	handle(resourcePutHandler, "", f.st, f.srv).ServeHTTP(rec, req)
	return rec.Code
}

func (f *rulesE2EFixture) isExistingFile(userID uint, p string) bool {
	scope, ok := f.scopes[userID]
	if !ok {
		return false
	}
	info, err := os.Stat(filepath.Join(scope, filepath.FromSlash(p)))
	return err == nil && !info.IsDir()
}

func (f *rulesE2EFixture) rowIndex(resp *rulesPreviewResponse) map[string]rulepolicy.Row {
	idx := map[string]rulepolicy.Row{}
	for _, row := range resp.Rows {
		idx[fmt.Sprintf("%d|%s", row.UserID, row.Path)] = row
	}
	return idx
}

// TestRulesPreviewDiffTableCrossChecksHTTP is the requested end-to-end
// verification: two users, nested deny rules, a representative-path diff table,
// and a cell-by-cell comparison against actual HTTP read/modify/download
// permissions before and after the versioned publish. It also asserts the
// preview itself changes nothing and that recursive operations and public
// shares honor the published rules.
func TestRulesPreviewDiffTableCrossChecksHTTP(t *testing.T) {
	f := newRulesE2EFixture(t)
	adminTok := f.tokenFor(f.admin)
	aliceTok := f.tokenFor(f.alice)
	bobTok := f.tokenFor(f.bob)
	tokens := map[uint]string{f.admin.ID: adminTok, f.alice.ID: aliceTok, f.bob.ID: bobTok}

	// ---- 1. Preview the candidate for the two ordinary users. ----
	rec := f.preview(map[string]any{
		"rules":   rulesNewRules(),
		"paths":   rulesRepresentativePaths(),
		"userIds": []uint{f.alice.ID, f.bob.ID},
	}, adminTok)
	if rec.Code != http.StatusOK {
		t.Fatalf("preview = %d body=%q; want 200", rec.Code, rec.Body.String())
	}
	var prev rulesPreviewResponse
	f.decode(rec, &prev)

	if prev.BaseVersion != 1 || prev.CurrentVersion != 1 {
		t.Errorf("preview versions = base %d current %d; want 1/1", prev.BaseVersion, prev.CurrentVersion)
	}
	if prev.DraftID == "" {
		t.Fatal("preview response missing draftId")
	}
	if prev.ExpiresAt.IsZero() {
		t.Error("preview response missing expiresAt")
	}
	if len(prev.Rows) != 2*len(rulesRepresentativePaths()) {
		t.Fatalf("rows = %d; want %d", len(prev.Rows), 2*len(rulesRepresentativePaths()))
	}

	idx := f.rowIndex(&prev)
	mustRow := func(userID uint, p string) rulepolicy.Row {
		t.Helper()
		row, ok := idx[fmt.Sprintf("%d|%s", userID, p)]
		if !ok {
			t.Fatalf("missing diff row for user %d path %s", userID, p)
		}
		return row
	}

	// Nested deny already live: the secret marker is blocked for alice under
	// the old set, and the candidate's deeper exact-file allow flips all three
	// effective capabilities to granted (last matching rule wins).
	marker := mustRow(f.alice.ID, "/projects/secret/marker.txt")
	if marker.Old.Read || marker.Old.Modify || marker.Old.Download {
		t.Errorf("alice marker old caps = %+v; want all false (nested deny)", marker.Old)
	}
	if !marker.New.Read || !marker.New.Modify || !marker.New.Download {
		t.Errorf("alice marker new caps = %+v; want all true (deeper allow wins)", marker.New)
	}
	if !marker.RuleChanged || !containsString(marker.Changes, "read") || !containsString(marker.Changes, "modify") || !containsString(marker.Changes, "download") {
		t.Errorf("alice marker changes=%v ruleChanged=%v; want all three capabilities changed", marker.Changes, marker.RuleChanged)
	}
	if marker.NewMatch == nil || marker.NewMatch.Scope != "global" || marker.NewMatch.Rule.Path != "/projects/secret/marker.txt" {
		t.Errorf("alice marker new match = %+v; want the exact-file allow rule", marker.NewMatch)
	}

	// The denied directory itself stays denied: the exact-file exception does
	// not match the directory path, and the deeper file under inner/ stays
	// denied by the directory prefix.
	if dir := mustRow(f.alice.ID, "/projects/secret"); dir.Old.Read || dir.New.Read {
		t.Errorf("alice /projects/secret read old=%v new=%v; want false/false", dir.Old.Read, dir.New.Read)
	}
	deep := mustRow(f.alice.ID, "/projects/secret/inner/deep.txt")
	if deep.Old.Read || deep.New.Read || deep.OldAllowed || deep.NewAllowed {
		t.Errorf("alice nested deep file must be denied both sides: oldAllowed=%v newAllowed=%v", deep.OldAllowed, deep.NewAllowed)
	}

	// The new /archive deny revokes the directory itself and its whole tree
	// for alice (the directory row flips too, which is why the summary counts
	// three lost rows per user for /archive*).
	if archiveDir := mustRow(f.alice.ID, "/archive"); !archiveDir.Old.Read || !archiveDir.Old.Modify || !archiveDir.Old.Download ||
		archiveDir.New.Read || archiveDir.New.Modify || archiveDir.New.Download {
		t.Errorf("alice /archive caps old=%+v new=%+v; want all true -> all false", archiveDir.Old, archiveDir.New)
	}
	for _, p := range []string{"/archive/old.txt", "/archive/inside/deep.txt"} {
		row := mustRow(f.alice.ID, p)
		if !row.Old.Read || !row.Old.Modify || !row.Old.Download {
			t.Errorf("alice %s old caps %+v; want all true", p, row.Old)
		}
		if row.New.Read || row.New.Modify || row.New.Download {
			t.Errorf("alice %s new caps %+v; want all false (new nested deny)", p, row.New)
		}
	}

	// Permission awareness: bob has Download but no write bit, so his modify
	// column is false on every row even where the rules allow. His archive
	// rows lose read/download but never show a modify transition.
	bobPublic := mustRow(f.bob.ID, "/projects/public.txt")
	if !bobPublic.Old.Read || !bobPublic.Old.Download || bobPublic.Old.Modify {
		t.Errorf("bob public old caps = %+v; want read+download, no modify", bobPublic.Old)
	}
	if bobPublic.New != bobPublic.Old || len(bobPublic.Changes) != 0 {
		t.Errorf("bob public should be unchanged: old=%+v new=%+v changes=%v", bobPublic.Old, bobPublic.New, bobPublic.Changes)
	}
	bobArchive := mustRow(f.bob.ID, "/archive/old.txt")
	if !bobArchive.Old.Read || bobArchive.Old.Modify || !bobArchive.Old.Download {
		t.Errorf("bob archive old caps = %+v; want read+download only", bobArchive.Old)
	}
	if bobArchive.New.Read || bobArchive.New.Modify || bobArchive.New.Download {
		t.Errorf("bob archive new caps = %+v; want all false", bobArchive.New)
	}
	if !containsString(bobArchive.Changes, "read") || !containsString(bobArchive.Changes, "download") || containsString(bobArchive.Changes, "modify") {
		t.Errorf("bob archive changes=%v; want [read download], no modify", bobArchive.Changes)
	}

	// Summary aggregates the transitions exactly as hand-counted. Each user
	// loses read/download on the three /archive* rows (dir + two files) and
	// gains them on the marker exception; alice additionally has the modify
	// bit, so her modify transitions are 3 lost / 1 gained while bob's modify
	// column is permission-gated off on both sides.
	if prev.Summary.TotalRows != 20 {
		t.Errorf("summary totalRows=%d; want 20", prev.Summary.TotalRows)
	}
	if d := prev.Summary.Deltas["read"]; d.Lost != 6 || d.Gained != 2 {
		t.Errorf("read delta = %+v; want lost 6 gained 2", d)
	}
	if d := prev.Summary.Deltas["modify"]; d.Lost != 3 || d.Gained != 1 {
		t.Errorf("modify delta = %+v; want lost 3 gained 1 (alice only)", d)
	}
	if d := prev.Summary.Deltas["download"]; d.Lost != 6 || d.Gained != 2 {
		t.Errorf("download delta = %+v; want lost 6 gained 2", d)
	}
	if len(prev.Summary.AffectedUserIDs) != 2 || prev.Summary.AffectedUserIDs[0] != f.alice.ID || prev.Summary.AffectedUserIDs[1] != f.bob.ID {
		t.Errorf("affected users = %v; want [%d %d]", prev.Summary.AffectedUserIDs, f.alice.ID, f.bob.ID)
	}

	// Self-lock analysis runs inside the preview but does not block it: the
	// admin's own scope only contains /manage, which the candidate never denies.
	if prev.SelfLock.Blocking {
		t.Fatalf("preview self-lock unexpectedly blocking: %+v", prev.SelfLock.BlockedPaths)
	}
	foundManageProbe := false
	for _, probe := range prev.SelfLock.Probes {
		if probe.Path == "/manage" {
			foundManageProbe = true
			if !probe.OldAllowed || !probe.NewAllowed {
				t.Errorf("admin /manage probe old=%v new=%v; want allowed/allowed", probe.OldAllowed, probe.NewAllowed)
			}
		}
	}
	if !foundManageProbe {
		t.Error("self-lock probes did not include the admin scope entry /manage")
	}

	// ---- 2. The preview must not change live access or configuration. ----
	if code := f.resourceStatus(aliceTok, "/archive/old.txt"); code != http.StatusOK {
		t.Errorf("preview leaked into live access: GET /archive/old.txt = %d; want 200 (old rules)", code)
	}
	if code := f.rawStatus(aliceTok, "/projects/secret/marker.txt"); code != http.StatusForbidden {
		t.Errorf("preview changed nested deny: GET raw marker = %d; want 403", code)
	}
	stateBefore := f.rulesState(adminTok)
	if stateBefore.Version != 1 || len(stateBefore.Rules) != 2 {
		t.Fatalf("live state changed after preview: version=%d rules=%d", stateBefore.Version, len(stateBefore.Rules))
	}

	// ---- 3. Cell-by-cell parity between table.Old and real HTTP (pre-publish). ----
	for _, row := range prev.Rows {
		assertCapabilitiesMatchHTTP(t, f, row, row.Old, tokens[row.UserID], "old")
	}

	// ---- 4. Publish the draft. ----
	pubRec := f.publish(map[string]any{"draftId": prev.DraftID}, adminTok)
	if pubRec.Code != http.StatusOK {
		t.Fatalf("publish = %d body=%q; want 200", pubRec.Code, pubRec.Body.String())
	}
	var pub rulesPublishResponse
	f.decode(pubRec, &pub)
	if pub.Version != 2 || pub.PreviousVersion != 1 {
		t.Errorf("publish result version=%d previous=%d; want 2/1", pub.Version, pub.PreviousVersion)
	}
	if len(pub.Rules) != len(rulesNewRules()) {
		t.Errorf("published rules count=%d; want %d", len(pub.Rules), len(rulesNewRules()))
	}
	stateAfter := f.rulesState(adminTok)
	if stateAfter.Version != 2 {
		t.Fatalf("GET rules state version=%d; want 2", stateAfter.Version)
	}
	if !rulesPathsEqual(stateAfter.Rules, rulesNewRules()) {
		t.Errorf("published rules differ from candidate:\n got %+v\nwant %+v", stateAfter.Rules, rulesNewRules())
	}

	// The consumed draft must not publish again.
	if rec := f.publish(map[string]any{"draftId": prev.DraftID}, adminTok); rec.Code != http.StatusNotFound {
		t.Errorf("republish consumed draft = %d; want 404, body=%q", rec.Code, rec.Body.String())
	}

	// ---- 5. Cell-by-cell parity between table.New and real HTTP (post-publish). ----
	// The report was computed from the same candidate now committed, so compare
	// against prev.Rows[*].New with the per-user tokens.
	for _, row := range prev.Rows {
		assertCapabilitiesMatchHTTP(t, f, row, row.New, tokens[row.UserID], "new")
	}

	// ---- 6. The administrator's own management path stays reachable. ----
	if code := f.resourceStatus(adminTok, "/manage/admin-notes.txt"); code != http.StatusOK {
		t.Errorf("admin GET /manage/admin-notes.txt = %d; want 200", code)
	}
	if code := f.rawStatus(adminTok, "/manage/admin-notes.txt"); code != http.StatusOK {
		t.Errorf("admin raw /manage/admin-notes.txt = %d; want 200", code)
	}

	// ---- 7. Recursive operations uniformly enforce the new rules. ----
	// Copying the allowed parent /archive would recurse into the newly denied
	// /archive/old.txt and /archive/inside: checkDescendants must reject and
	// the destination tree must not appear.
	copyArchive := f.serve(resourcePatchHandler(diskcache.NewNoOp()), http.MethodPatch,
		"/archive?action=copy&destination=/archive-copy", aliceTok, nil)
	if copyArchive.Code != http.StatusForbidden {
		t.Errorf("recursive copy /archive = %d body=%q; want 403", copyArchive.Code, copyArchive.Body.String())
	}
	if _, err := os.Stat(filepath.Join(f.scopes[f.alice.ID], "archive-copy")); !os.IsNotExist(err) {
		t.Errorf("denied recursive copy created /archive-copy (stat err=%v)", err)
	}

	// The entirely allowed /clean tree still copies under the new rules.
	copyClean := f.serve(resourcePatchHandler(diskcache.NewNoOp()), http.MethodPatch,
		"/clean?action=copy&destination=/clean-copy", aliceTok, nil)
	if copyClean.Code != http.StatusOK {
		t.Errorf("recursive copy /clean = %d body=%q; want 200", copyClean.Code, copyClean.Body.String())
	}
	if _, err := os.Stat(filepath.Join(f.scopes[f.alice.ID], "clean-copy", "file.txt")); err != nil {
		t.Errorf("allowed recursive copy did not produce clean-copy/file.txt: %v", err)
	}

	// Recursive listing filters denied entries instead of leaking them.
	recList := f.serve(resourceGetRecursiveHandler, http.MethodGet, "/archive", aliceTok, nil)
	if recList.Code != http.StatusOK {
		t.Errorf("recursive GET /archive = %d body=%q; want 200", recList.Code, recList.Body.String())
	}
	var entries []RecursiveEntry
	f.decode(recList, &entries)
	for _, e := range entries {
		if strings.Contains(e.Path, "old.txt") || strings.Contains(e.Path, "deep.txt") {
			t.Errorf("recursive listing leaked denied entry %q", e.Path)
		}
	}

	// Delete through the parent must not remove the denied subtree.
	delArchive := f.serve(resourceDeleteHandler(diskcache.NewNoOp()), http.MethodDelete, "/archive", aliceTok, nil)
	if delArchive.Code != http.StatusForbidden {
		t.Errorf("recursive delete /archive = %d; want 403", delArchive.Code)
	}
	if _, err := os.Stat(filepath.Join(f.scopes[f.alice.ID], "archive", "old.txt")); err != nil {
		t.Errorf("denied descendant was deleted through parent: %v", err)
	}

	// ---- 8. Public shares use the new rules (existing links included). ----
	if err := f.st.Share.Save(&share.Link{Hash: "share-archive", UserID: f.alice.ID, Path: "/archive"}); err != nil {
		t.Fatalf("save archive share: %v", err)
	}
	if err := f.st.Share.Save(&share.Link{Hash: "share-projects", UserID: f.alice.ID, Path: "/projects"}); err != nil {
		t.Fatalf("save projects share: %v", err)
	}

	// Public share requests use the raw first path segment as the share hash
	// (ifPathWithName splits on "/"), so the URL path is set without a leading
	// slash, mirroring TestPublicShareHandlerRules.
	publicProbe := func(h handleFunc, target string) int {
		req, err := http.NewRequest(http.MethodGet, "h", http.NoBody)
		if err != nil {
			t.Fatalf("new public request: %v", err)
		}
		req.URL.Path = target
		rec := httptest.NewRecorder()
		handle(h, "", f.st, f.srv).ServeHTTP(rec, req)
		return rec.Code
	}
	publicDL := func(target string) int { return publicProbe(publicDlHandler, target) }
	publicList := func(target string) int { return publicProbe(publicShareHandler, target) }

	// The archive share was reachable under the old rules; after publish the
	// new deny applies to the existing share link.
	if code := publicDL("share-archive/old.txt"); code != http.StatusForbidden {
		t.Errorf("public share of newly denied /archive/old.txt = %d; want 403", code)
	}
	if code := publicDL("share-projects/public.txt"); code != http.StatusOK {
		t.Errorf("public share of allowed /projects/public.txt = %d; want 200", code)
	}
	if code := publicDL("share-projects/secret/inner/deep.txt"); code != http.StatusForbidden {
		t.Errorf("nested deny through public share = %d; want 403", code)
	}
	if code := publicDL("share-projects/secret/marker.txt"); code != http.StatusOK {
		t.Errorf("deeper allow through public share marker = %d; want 200", code)
	}
	if code := publicList("share-projects/"); code != http.StatusOK {
		t.Errorf("public listing of /projects share = %d; want 200", code)
	}
	if code := publicList("share-archive/"); code != http.StatusForbidden {
		t.Errorf("public listing of denied /archive share = %d; want 403", code)
	}
}

// assertCapabilitiesMatchHTTP probes the three real HTTP capability surfaces
// for one diff row and compares the status outcomes to the table's caps.
func assertCapabilitiesMatchHTTP(t *testing.T, f *rulesE2EFixture, row rulepolicy.Row, caps rulepolicy.Capabilities, token, phase string) {
	t.Helper()

	readCode := f.resourceStatus(token, row.Path)
	if got := readCode == http.StatusOK; got != caps.Read {
		t.Errorf("[%s] table %s user %d path %s read=%v but GET /api/resources = %d",
			phase, phase, row.UserID, row.Path, caps.Read, readCode)
	}

	downloadCode := f.rawStatus(token, row.Path)
	if got := downloadCode == http.StatusOK; got != caps.Download {
		t.Errorf("[%s] table %s user %d path %s download=%v but GET /api/raw = %d",
			phase, phase, row.UserID, row.Path, caps.Download, downloadCode)
	}

	if f.isExistingFile(row.UserID, row.Path) {
		modifyCode := f.putStatus(token, row.Path, "parity-probe")
		if got := modifyCode == http.StatusOK; got != caps.Modify {
			t.Errorf("[%s] table %s user %d path %s modify=%v but PUT = %d",
				phase, phase, row.UserID, row.Path, caps.Modify, modifyCode)
		}
	}
}

func containsString(xs []string, want string) bool {
	for _, x := range xs {
		if x == want {
			return true
		}
	}
	return false
}

func rulesPathsEqual(got, want []rules.Rule) bool {
	if len(got) != len(want) {
		return false
	}
	for i := range want {
		if got[i].Allow != want[i].Allow || got[i].Regex != want[i].Regex || got[i].Path != want[i].Path {
			return false
		}
	}
	return true
}

// TestRulesPublishRejectsExpiredPreview verifies the TTL gate with a frozen
// clock: an expired draft is refused with 410 and the live configuration is
// untouched.
func TestRulesPublishRejectsExpiredPreview(t *testing.T) {
	f := newRulesE2EFixture(t)
	adminTok := f.tokenFor(f.admin)

	// Replace the draft registry/coordinator with one driven by a controllable
	// clock so expiry is deterministic and fast.
	now := time.Now()
	clock := func() time.Time { return now }
	drafts := rulepolicy.NewDraftStore(rulepolicy.WithClock(clock))
	f.st.RuleDrafts = drafts
	f.st.RulePublisher = rulepolicy.NewPublisher(f.st.Settings, drafts)

	rec := f.preview(map[string]any{
		"rules":      rulesNewRules(),
		"paths":      rulesRepresentativePaths(),
		"userIds":    []uint{f.alice.ID},
		"ttlSeconds": 1,
	}, adminTok)
	if rec.Code != http.StatusOK {
		t.Fatalf("preview = %d body=%q", rec.Code, rec.Body.String())
	}
	var prev rulesPreviewResponse
	f.decode(rec, &prev)

	now = now.Add(2 * time.Second) // preview ticket aged past its 1s TTL

	pubRec := f.publish(map[string]any{"draftId": prev.DraftID}, adminTok)
	if pubRec.Code != http.StatusGone {
		t.Fatalf("publish expired draft = %d body=%q; want 410", pubRec.Code, pubRec.Body.String())
	}
	var apiErr ruleAPIError
	f.decode(pubRec, &apiErr)
	if apiErr.Code != "preview_expired" {
		t.Errorf("error code = %q; want preview_expired (body=%s)", apiErr.Code, pubRec.Body.String())
	}

	state := f.rulesState(adminTok)
	if state.Version != 1 || len(state.Rules) != 2 {
		t.Fatalf("expired publish changed live config: version=%d rules=%d", state.Version, len(state.Rules))
	}
}

// TestRulesPublishRejectsSelfLock verifies the administrator reachability
// re-check: candidate rules that revoke the admin's own scope entry (or root)
// are rejected with 422, version/rules stay at the previous revision, and the
// admin keeps HTTP access to the management path.
func TestRulesPublishRejectsSelfLock(t *testing.T) {
	t.Run("denies admin scope entry /manage", func(t *testing.T) {
		f := newRulesE2EFixture(t)
		adminTok := f.tokenFor(f.admin)

		candidate := []rules.Rule{
			{Path: "/", Allow: true},
			{Path: "/manage", Allow: false},
		}
		rec := f.preview(map[string]any{
			"rules":   candidate,
			"paths":   []string{"/manage/admin-notes.txt"},
			"userIds": []uint{f.alice.ID},
		}, adminTok)
		if rec.Code != http.StatusOK {
			t.Fatalf("preview = %d body=%q", rec.Code, rec.Body.String())
		}
		var prev rulesPreviewResponse
		f.decode(rec, &prev)
		if !prev.SelfLock.Blocking || !containsString(prev.SelfLock.BlockedPaths, "/manage") {
			t.Fatalf("preview selfLock = %+v; want blocking /manage", prev.SelfLock)
		}

		pubRec := f.publish(map[string]any{"draftId": prev.DraftID}, adminTok)
		if pubRec.Code != http.StatusUnprocessableEntity {
			t.Fatalf("self-lock publish = %d body=%q; want 422", pubRec.Code, pubRec.Body.String())
		}
		var apiErr ruleAPIError
		f.decode(pubRec, &apiErr)
		if apiErr.Code != "self_lock_risk" {
			t.Errorf("error code = %q; want self_lock_risk", apiErr.Code)
		}

		state := f.rulesState(adminTok)
		if state.Version != 1 || !rulesPathsEqual(state.Rules, rulesOldRules()) {
			t.Fatalf("self-lock rejection partially applied: version=%d rules=%+v", state.Version, state.Rules)
		}
		if code := f.resourceStatus(adminTok, "/manage/admin-notes.txt"); code != http.StatusOK {
			t.Errorf("admin management path after rejected publish = %d; want 200", code)
		}
	})

	t.Run("denies root", func(t *testing.T) {
		f := newRulesE2EFixture(t)
		adminTok := f.tokenFor(f.admin)

		rec := f.preview(map[string]any{
			"rules": []rules.Rule{{Path: "/", Allow: false}},
			"paths": []string{"/"},
		}, adminTok)
		if rec.Code != http.StatusOK {
			t.Fatalf("preview = %d body=%q", rec.Code, rec.Body.String())
		}
		var prev rulesPreviewResponse
		f.decode(rec, &prev)
		if !prev.SelfLock.Blocking || !containsString(prev.SelfLock.BlockedPaths, "/") {
			t.Fatalf("root-lock selfLock = %+v; want blocking /", prev.SelfLock)
		}

		pubRec := f.publish(map[string]any{"draftId": prev.DraftID}, adminTok)
		if pubRec.Code != http.StatusUnprocessableEntity {
			t.Fatalf("root-lock publish = %d; want 422 body=%q", pubRec.Code, pubRec.Body.String())
		}
		if state := f.rulesState(adminTok); state.Version != 1 {
			t.Errorf("root-lock rejection advanced version to %d", state.Version)
		}
	})
}

// TestRulesPublishVersionConflictOnConcurrentChanges covers the version
// re-validation under concurrent configuration modification: a preview whose
// base version was superseded by a legacy settings save is rejected 409, and
// N simultaneous publishes of drafts bound to the same version produce exactly
// one commit; all losers get a version conflict and the store never ends in a
// mixed state.
func TestRulesPublishVersionConflictOnConcurrentChanges(t *testing.T) {
	t.Run("stale preview after legacy settings change", func(t *testing.T) {
		f := newRulesE2EFixture(t)
		adminTok := f.tokenFor(f.admin)

		prevRec := f.preview(map[string]any{
			"rules":   rulesNewRules(),
			"paths":   rulesRepresentativePaths(),
			"userIds": []uint{f.alice.ID},
		}, adminTok)
		if prevRec.Code != http.StatusOK {
			t.Fatalf("preview = %d", prevRec.Code)
		}
		var prev rulesPreviewResponse
		f.decode(prevRec, &prev)

		// Another configuration change lands through the legacy settings endpoint
		// (the same document the admin settings page saves). It changes Rules and
		// therefore advances the rules revision server-side.
		changeRec := f.serve(settingsPutHandler, http.MethodPut, "/api/settings", adminTok,
			map[string]any{"rules": []rules.Rule{{Path: "/external", Allow: false}}})
		if changeRec.Code != http.StatusOK {
			t.Fatalf("legacy settings PUT = %d body=%q", changeRec.Code, changeRec.Body.String())
		}
		if state := f.rulesState(adminTok); state.Version != 2 {
			t.Fatalf("legacy rules change version = %d; want 2", state.Version)
		}

		pubRec := f.publish(map[string]any{"draftId": prev.DraftID}, adminTok)
		if pubRec.Code != http.StatusConflict {
			t.Fatalf("stale publish = %d body=%q; want 409", pubRec.Code, pubRec.Body.String())
		}
		var apiErr ruleAPIError
		f.decode(pubRec, &apiErr)
		if apiErr.Code != "rules_version_conflict" {
			t.Errorf("error code = %q; want rules_version_conflict", apiErr.Code)
		}
		details, _ := apiErr.Extra.(map[string]any)
		if details["currentVersion"] != float64(2) || details["expectedVersion"] != float64(1) {
			t.Errorf("conflict details = %+v; want current 2 expected 1", apiErr.Extra)
		}

		// The external configuration, not the stale draft, remains live.
		state := f.rulesState(adminTok)
		if state.Version != 2 || len(state.Rules) != 1 || state.Rules[0].Path != "/external" {
			t.Fatalf("stale publish altered live config: %+v", state)
		}
	})

	t.Run("concurrent publishes same base version", func(t *testing.T) {
		f := newRulesE2EFixture(t)
		adminTok := f.tokenFor(f.admin)

		const n = 8
		draftIDs := make([]string, n)
		for i := 0; i < n; i++ {
			rec := f.preview(map[string]any{
				"rules":   rulesNewRules(),
				"paths":   []string{"/archive/old.txt"},
				"userIds": []uint{f.alice.ID},
			}, adminTok)
			if rec.Code != http.StatusOK {
				t.Fatalf("preview %d = %d body=%q", i, rec.Code, rec.Body.String())
			}
			var prev rulesPreviewResponse
			f.decode(rec, &prev)
			draftIDs[i] = prev.DraftID
		}

		pubHandler := handle(rulesPublishHandler, "", f.st, f.srv)
		var wg sync.WaitGroup
		start := make(chan struct{})
		codes := make([]int, n)
		for i := 0; i < n; i++ {
			wg.Add(1)
			go func(i int) {
				defer wg.Done()
				<-start
				body, _ := json.Marshal(map[string]string{"draftId": draftIDs[i]})
				req := httptest.NewRequest(http.MethodPost, "/api/settings/rules/publish", bytes.NewReader(body))
				req.Header.Set("Content-Type", "application/json")
				req.Header.Set("X-Auth", adminTok)
				rec := httptest.NewRecorder()
				pubHandler.ServeHTTP(rec, req)
				codes[i] = rec.Code
			}(i)
		}
		close(start)
		wg.Wait()

		wins, conflicts, others := 0, 0, 0
		for _, code := range codes {
			switch code {
			case http.StatusOK:
				wins++
			case http.StatusConflict:
				conflicts++
			default:
				others++
			}
		}
		if wins != 1 || conflicts != n-1 || others != 0 {
			t.Fatalf("concurrent publish codes=%v (wins=%d conflicts=%d others=%d); want exactly one 200 and seven 409",
				codes, wins, conflicts, others)
		}

		state := f.rulesState(adminTok)
		if state.Version != 2 {
			t.Errorf("final version = %d; want exactly one bump to 2", state.Version)
		}
		if !rulesPathsEqual(state.Rules, rulesNewRules()) {
			t.Errorf("winning rules are not the candidate set: %+v", state.Rules)
		}

		// The versioned flow remains usable after the race: a fresh preview at
		// version 2 publishes as version 3.
		next := f.preview(map[string]any{
			"rules":   append(rulesNewRules(), rules.Rule{Path: "/after-race", Allow: false}),
			"paths":   []string{"/after-race/x.txt"},
			"userIds": []uint{f.alice.ID},
		}, adminTok)
		var nextPrev rulesPreviewResponse
		f.decode(next, &nextPrev)
		okRec := f.publish(map[string]any{"draftId": nextPrev.DraftID}, adminTok)
		if okRec.Code != http.StatusOK {
			t.Fatalf("post-race publish = %d body=%q; want 200", okRec.Code, okRec.Body.String())
		}
		if state := f.rulesState(adminTok); state.Version != 3 {
			t.Errorf("post-race version = %d; want 3", state.Version)
		}
	})
}

// TestRulesEndpointsRequireAdmin checks authentication and authorization on
// the new management endpoints.
func TestRulesEndpointsRequireAdmin(t *testing.T) {
	f := newRulesE2EFixture(t)
	aliceTok := f.tokenFor(f.alice)

	body := map[string]any{"rules": rulesNewRules(), "paths": []string{"/"}}
	if rec := f.preview(body, ""); rec.Code != http.StatusUnauthorized {
		t.Errorf("preview without token = %d; want 401", rec.Code)
	}
	if rec := f.preview(body, aliceTok); rec.Code != http.StatusForbidden {
		t.Errorf("preview as non-admin alice = %d; want 403 body=%q", rec.Code, rec.Body.String())
	}
	if rec := f.publish(map[string]any{"draftId": "whatever"}, aliceTok); rec.Code != http.StatusForbidden {
		t.Errorf("publish as non-admin alice = %d; want 403", rec.Code)
	}
	if rec := f.serve(rulesStateHandler, http.MethodGet, "/api/settings/rules", aliceTok, nil); rec.Code != http.StatusForbidden {
		t.Errorf("rules state as alice = %d; want 403", rec.Code)
	}
}

// TestRulesRoutesWiredIntoFullRouter builds the production router via
// NewHandler and drives the rules flow over a real HTTP listener, proving the
// new routes are registered (including the {id} draft route), the auth/admin
// middleware chain runs and the shared storage coordinator works across the
// separately constructed route handlers.
func TestRulesRoutesWiredIntoFullRouter(t *testing.T) {
	f := newRulesE2EFixture(t)
	adminTok := f.tokenFor(f.admin)
	aliceTok := f.tokenFor(f.alice)

	assets := fstest.MapFS{
		"public/index.html": &fstest.MapFile{Data: []byte("<!doctype html><title>fb</title>")},
	}
	router, err := NewHandler(
		nil, // ImgService: only the image preview route uses it
		diskcache.NewNoOp(),
		newMemoryUploadCache(),
		f.st,
		f.srv,
		assets,
	)
	if err != nil {
		t.Fatalf("NewHandler: %v", err)
	}
	ts := httptest.NewServer(router)
	defer ts.Close()

	do := func(method, path, token string, body any) (int, string) {
		t.Helper()
		var rdr io.Reader
		if body != nil {
			raw, _ := json.Marshal(body)
			rdr = bytes.NewReader(raw)
		}
		req, err := http.NewRequest(method, ts.URL+path, rdr)
		if err != nil {
			t.Fatalf("request: %v", err)
		}
		if body != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		if token != "" {
			req.Header.Set("X-Auth", token)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("do request: %v", err)
		}
		defer resp.Body.Close()
		data, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(data)
	}

	if code, body := do(http.MethodGet, "/api/settings/rules", "", nil); code != http.StatusUnauthorized {
		t.Errorf("full router GET rules without token = %d body=%s; want 401", code, body)
	}
	if code, _ := do(http.MethodPost, "/api/settings/rules/preview", aliceTok,
		map[string]any{"rules": rulesNewRules(), "paths": []string{"/"}}); code != http.StatusForbidden {
		t.Errorf("full router preview as alice = %d; want 403", code)
	}

	code, body := do(http.MethodPost, "/api/settings/rules/preview", adminTok, map[string]any{
		"rules":   rulesNewRules(),
		"paths":   rulesRepresentativePaths(),
		"userIds": []uint{f.alice.ID, f.bob.ID},
	})
	if code != http.StatusOK {
		t.Fatalf("full router preview = %d body=%s; want 200", code, body)
	}
	var prev rulesPreviewResponse
	if err := json.Unmarshal([]byte(body), &prev); err != nil {
		t.Fatalf("decode preview: %v", err)
	}

	// The draft-by-id route is registered and returns 404 for an unknown id.
	if code, _ := do(http.MethodGet, "/api/settings/rules/drafts/does-not-exist", adminTok, nil); code != http.StatusNotFound {
		t.Errorf("GET unknown draft = %d; want 404", code)
	}
	// The just-created draft is fetchable through the same route.
	if code, draftBody := do(http.MethodGet, "/api/settings/rules/drafts/"+prev.DraftID, adminTok, nil); code != http.StatusOK {
		t.Errorf("GET draft = %d body=%s; want 200", code, draftBody)
	}

	code, body = do(http.MethodPost, "/api/settings/rules/publish", adminTok,
		map[string]string{"draftId": prev.DraftID})
	if code != http.StatusOK {
		t.Fatalf("full router publish = %d body=%s; want 200", code, body)
	}
	var pub rulesPublishResponse
	if err := json.Unmarshal([]byte(body), &pub); err != nil || pub.Version != 2 {
		t.Fatalf("publish response=%s err=%v; want version 2", body, err)
	}

	if code, body := do(http.MethodGet, "/api/settings/rules", adminTok, nil); code != http.StatusOK {
		t.Errorf("GET rules after publish = %d body=%s; want 200", code, body)
	} else {
		var state rulesStateResponse
		if err := json.Unmarshal([]byte(body), &state); err != nil || state.Version != 2 {
			t.Errorf("state body=%s err=%v; want version 2", body, err)
		}
	}

	// A published rule change is live through the same router's resource route:
	// alice is now denied /archive/old.txt over real HTTP.
	code, _ = do(http.MethodGet, "/api/raw/archive/old.txt", aliceTok, nil)
	if code != http.StatusForbidden {
		t.Errorf("live router raw /archive/old.txt after publish = %d; want 403", code)
	}
}

// TestRulesPreviewRejectsInvalidRegex ensures a broken regex is a 400 with no
// draft effect and no version advance, including the inline publish path.
func TestRulesPreviewRejectsInvalidRegex(t *testing.T) {
	f := newRulesE2EFixture(t)
	adminTok := f.tokenFor(f.admin)

	bad := []rules.Rule{{Regex: true, Allow: false, Path: "[unclosed", Regexp: &rules.Regexp{Raw: "[unclosed"}}}
	rec := f.preview(map[string]any{"rules": bad, "paths": []string{"/x"}}, adminTok)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("bad regex preview = %d body=%q; want 400", rec.Code, rec.Body.String())
	}
	var apiErr ruleAPIError
	f.decode(rec, &apiErr)
	if apiErr.Code != "invalid_rules" {
		t.Errorf("code = %q; want invalid_rules", apiErr.Code)
	}
	if state := f.rulesState(adminTok); state.Version != 1 {
		t.Errorf("invalid preview advanced version to %d", state.Version)
	}

	// Inline publish with a bad regex is rejected by the same validation gate.
	pubRec := f.publish(map[string]any{
		"baseVersion": 1,
		"rules":       bad,
	}, adminTok)
	if pubRec.Code != http.StatusBadRequest {
		t.Fatalf("inline bad regex publish = %d body=%q; want 400", pubRec.Code, pubRec.Body.String())
	}
}
