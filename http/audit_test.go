package fbhttp

import (
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/asdine/storm/v3"
	"github.com/golang-jwt/jwt/v5"

	"github.com/filebrowser/filebrowser/v2/audit"
	"github.com/filebrowser/filebrowser/v2/diskcache"
	"github.com/filebrowser/filebrowser/v2/frontend"
	"github.com/filebrowser/filebrowser/v2/img"
	"github.com/filebrowser/filebrowser/v2/settings"
	"github.com/filebrowser/filebrowser/v2/storage"
	"github.com/filebrowser/filebrowser/v2/storage/bolt"
	"github.com/filebrowser/filebrowser/v2/users"
)

// auditScenario is the end-to-end two-user interleaving verification for the
// bounded operation audit log. It drives the real routed handler
// (NewHandler + mux + auth + the handle wrapper) against a bolt-backed
// storage and on-disk per-user scopes.
type auditScenario struct {
	t       *testing.T
	root    string
	st      *storage.Storage
	handler http.Handler
	key     []byte

	admin *users.User
	alice *users.User
	bob   *users.User

	adminToken string
	aliceToken string
	bobToken   string
}

type auditExpect struct {
	requestID   string
	username    string
	action      string
	path        string
	destination string
	affected    int
}

func newAuditScenario(t *testing.T) *auditScenario {
	t.Helper()

	root := t.TempDir()
	for _, d := range []string{
		filepath.Join(root, "alice", "proj", "sub"),
		filepath.Join(root, "alice", "deltree", "sub"),
		filepath.Join(root, "bob", "bdeltree", "sub"),
	} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", d, err)
		}
	}
	write := func(rel, content string) {
		t.Helper()
		p := filepath.Join(root, rel)
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatalf("write %s: %v", p, err)
		}
	}
	write("alice/a-move.txt", "alice move me")
	write("alice/proj/p1.txt", "p1")
	write("alice/proj/sub/p2.txt", "p2")
	write("alice/deltree/d1.txt", "d1")
	write("alice/deltree/sub/d2.txt", "d2")
	write("alice/shareme.txt", "share-me")
	write("alice/pwshare.txt", "pw-share")
	write("bob/b-move.txt", "bob move me")
	write("bob/bdeltree/d1.txt", "d1")
	write("bob/bdeltree/sub/d2.txt", "d2")
	write("bob/bshare.txt", "b-share")
	write("bob/b-pwshare.txt", "bob-pw-share")

	db, err := storm.Open(filepath.Join(t.TempDir(), "db"))
	if err != nil {
		t.Fatalf("open storm db: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })

	st, err := bolt.NewStorage(db)
	if err != nil {
		t.Fatalf("bolt storage: %v", err)
	}

	key := []byte("audit-test-signing-key-0123456789")
	if err := st.Settings.Save(&settings.Settings{Key: key, MinimumPasswordLength: 1}); err != nil {
		t.Fatalf("save settings: %v", err)
	}

	adminPerm := users.Permissions{
		Admin: true, Create: true, Modify: true, Rename: true,
		Delete: true, Share: true, Download: true,
	}
	userPerm := users.Permissions{
		Create: true, Modify: true, Rename: true,
		Delete: true, Share: true, Download: true,
	}

	admin := &users.User{Username: "admin", Password: "pw", Scope: "/", Perm: adminPerm}
	alice := &users.User{Username: "alice", Password: "pw", Scope: "/alice", Perm: userPerm}
	bob := &users.User{Username: "bob", Password: "pw", Scope: "/bob", Perm: userPerm}
	for _, u := range []*users.User{admin, alice, bob} {
		if err := st.Users.Save(u); err != nil {
			t.Fatalf("save user %s: %v", u.Username, err)
		}
	}

	server := &settings.Server{Root: root}
	uploadCache, err := NewUploadCache("")
	if err != nil {
		t.Fatalf("upload cache: %v", err)
	}
	assetsFs, err := fs.Sub(frontend.Assets(), "dist")
	if err != nil {
		t.Fatalf("assets fs: %v", err)
	}

	handler, err := NewHandler(img.New(2), diskcache.NewNoOp(), uploadCache, st, server, assetsFs)
	if err != nil {
		t.Fatalf("NewHandler: %v", err)
	}

	s := &auditScenario{
		t: t, root: root, st: st, handler: handler, key: key,
		admin: admin, alice: alice, bob: bob,
		adminToken: auditTestToken(t, admin, key),
		aliceToken: auditTestToken(t, alice, key),
		bobToken:   auditTestToken(t, bob, key),
	}
	return s
}

func auditTestToken(t *testing.T, u *users.User, key []byte) string {
	t.Helper()
	claims := &authToken{
		User: userInfo{ID: u.ID, Username: u.Username, Perm: u.Perm},
		RegisteredClaims: jwt.RegisteredClaims{
			IssuedAt:  jwt.NewNumericDate(time.Now().Add(-time.Minute)),
			ExpiresAt: jwt.NewNumericDate(time.Now().Add(time.Hour)),
		},
	}
	tok, err := jwt.NewWithClaims(jwt.SigningMethodHS256, claims).SignedString(key)
	if err != nil {
		t.Fatalf("sign token for %s: %v", u.Username, err)
	}
	return tok
}

// do performs one request through the full routed handler and returns the
// recorder. reqID may be empty to let the server mint one.
func (s *auditScenario) do(method, target, token, reqID, body string) *httptest.ResponseRecorder {
	s.t.Helper()
	var bodyReader io.Reader
	if body != "" {
		bodyReader = strings.NewReader(body)
	}
	req := httptest.NewRequest(method, target, bodyReader)
	if token != "" {
		req.Header.Set("X-Auth", token)
	}
	if reqID != "" {
		req.Header.Set(requestIDHeader, reqID)
	}
	rec := httptest.NewRecorder()
	s.handler.ServeHTTP(rec, req)
	return rec
}

func (s *auditScenario) expectStatus(rec *httptest.ResponseRecorder, want int, context string) {
	s.t.Helper()
	if rec.Code != want {
		s.t.Fatalf("%s: expected status %d, got %d body=%q", context, want, rec.Code, rec.Body.String())
	}
}

func (s *auditScenario) queryAudit(token, rawQuery string) (*httptest.ResponseRecorder, auditListResponse) {
	s.t.Helper()
	target := "/api/audit"
	if rawQuery != "" {
		target += "?" + rawQuery
	}
	rec := s.do(http.MethodGet, target, token, "", "")
	if rec.Code != http.StatusOK {
		s.t.Fatalf("audit query %q: status %d body=%q", rawQuery, rec.Code, rec.Body.String())
	}
	var resp auditListResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		s.t.Fatalf("decode audit response: %v body=%q", err, rec.Body.String())
	}
	return rec, resp
}

func (s *auditScenario) createShare(token, path, password string) shareResponse {
	s.t.Helper()
	body := "{}"
	if password != "" {
		body = fmt.Sprintf(`{"password":%q,"expires":"2","unit":"hours"}`, password)
	}
	rec := s.do(http.MethodPost, "/api/share"+path, token, "", body)
	s.expectStatus(rec, http.StatusOK, "create share "+path)
	var link shareResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &link); err != nil {
		s.t.Fatalf("decode share response: %v body=%q", err, rec.Body.String())
	}
	if link.Hash == "" {
		s.t.Fatalf("share response missing hash: %q", rec.Body.String())
	}
	return link
}

func moveQuery(dst string) string {
	q := url.Values{}
	q.Set("action", "rename")
	q.Set("destination", dst)
	return q.Encode()
}

// TestAuditTwoUsersInterleaved drives an alternating sequence of moves,
// recursive deletes and share revocations as alice and bob, then verifies the
// audit order, per-entry fields, affected counts, request-id correlation,
// admin/user filtering and the read-permission boundary.
func TestAuditTwoUsersInterleaved(t *testing.T) {
	s := newAuditScenario(t)

	var want []auditExpect

	// 1. Alice moves a single file; the client supplies the request id.
	rec := s.do(http.MethodPatch, "/api/resources/a-move.txt?"+moveQuery("/a-moved.txt"),
		s.aliceToken, "audit-rid-01", "")
	s.expectStatus(rec, http.StatusOK, "alice move file")
	if got := rec.Header().Get(requestIDHeader); got != "audit-rid-01" {
		t.Fatalf("X-Request-ID echo = %q, want audit-rid-01", got)
	}
	want = append(want, auditExpect{"audit-rid-01", "alice", "move", "/a-move.txt", "/a-moved.txt", 1})
	if _, err := os.Stat(filepath.Join(s.root, "alice", "a-moved.txt")); err != nil {
		t.Fatalf("moved file missing at destination: %v", err)
	}
	if _, err := os.Stat(filepath.Join(s.root, "alice", "a-move.txt")); !os.IsNotExist(err) {
		t.Fatalf("source file still present after move: err=%v", err)
	}

	// 2. Bob moves his own file interleaved between Alice's operations.
	rec = s.do(http.MethodPatch, "/api/resources/b-move.txt?"+moveQuery("/b-moved.txt"),
		s.bobToken, "audit-rid-02", "")
	s.expectStatus(rec, http.StatusOK, "bob move file")
	want = append(want, auditExpect{"audit-rid-02", "bob", "move", "/b-move.txt", "/b-moved.txt", 1})

	// 3. Alice recursively deletes a directory tree (4 nodes incl. root).
	rec = s.do(http.MethodDelete, "/api/resources/deltree", s.aliceToken, "audit-rid-03", "")
	s.expectStatus(rec, http.StatusNoContent, "alice recursive delete")
	want = append(want, auditExpect{"audit-rid-03", "alice", "delete", "/deltree", "", 4})
	if _, err := os.Stat(filepath.Join(s.root, "alice", "deltree")); !os.IsNotExist(err) {
		t.Fatalf("recursive delete did not remove deltree: err=%v", err)
	}

	// 4. Bob recursively deletes his own tree.
	rec = s.do(http.MethodDelete, "/api/resources/bdeltree", s.bobToken, "audit-rid-04", "")
	s.expectStatus(rec, http.StatusNoContent, "bob recursive delete")
	want = append(want, auditExpect{"audit-rid-04", "bob", "delete", "/bdeltree", "", 4})

	// 5-6. Each user creates a share (share creation is intentionally not an
	// audited action; it only sets up the revocation scenario).
	shareA1 := s.createShare(s.aliceToken, "/shareme.txt", "")
	shareB1 := s.createShare(s.bobToken, "/bshare.txt", "")

	// 7. Permission negative: Alice must not revoke Bob's share. This failed
	// attempt must produce no audit entry and must not delete the share.
	rec = s.do(http.MethodDelete, "/api/share/"+shareB1.Hash, s.aliceToken, "audit-rid-neg-1", "")
	s.expectStatus(rec, http.StatusForbidden, "alice revoke bob share")
	if _, err := s.st.Share.GetByHash(shareB1.Hash); err != nil {
		t.Fatalf("bob share must survive a forbidden cross-user revoke: %v", err)
	}

	// 8. Alice revokes her own share.
	rec = s.do(http.MethodDelete, "/api/share/"+shareA1.Hash, s.aliceToken, "audit-rid-07", "")
	s.expectStatus(rec, http.StatusNoContent, "alice revoke share")
	want = append(want, auditExpect{"audit-rid-07", "alice", "share_revoke", "/shareme.txt", "", 1})
	if _, err := s.st.Share.GetByHash(shareA1.Hash); err == nil {
		t.Fatal("alice share still exists after revocation")
	}

	// 9. Bob revokes his own share.
	rec = s.do(http.MethodDelete, "/api/share/"+shareB1.Hash, s.bobToken, "audit-rid-08", "")
	s.expectStatus(rec, http.StatusNoContent, "bob revoke share")
	want = append(want, auditExpect{"audit-rid-08", "bob", "share_revoke", "/bshare.txt", "", 1})

	// 10. Alice recursively moves a directory tree (4 nodes).
	rec = s.do(http.MethodPatch, "/api/resources/proj?"+moveQuery("/proj-moved"),
		s.aliceToken, "audit-rid-09", "")
	s.expectStatus(rec, http.StatusOK, "alice recursive move")
	want = append(want, auditExpect{"audit-rid-09", "alice", "move", "/proj", "/proj-moved", 4})
	for _, rel := range []string{"proj-moved/p1.txt", "proj-moved/sub/p2.txt"} {
		if _, err := os.Stat(filepath.Join(s.root, "alice", rel)); err != nil {
			t.Fatalf("moved tree missing %s: %v", rel, err)
		}
	}
	if _, err := os.Stat(filepath.Join(s.root, "alice", "proj")); !os.IsNotExist(err) {
		t.Fatalf("source tree proj still present after recursive move")
	}

	// 11-12. Password-protected shares, created so the secret-leak check has
	// real server-side secrets to look for.
	shareA2 := s.createShare(s.aliceToken, "/pwshare.txt", "AliceSecret-9f3k2q")
	shareB2 := s.createShare(s.bobToken, "/b-pwshare.txt", "BobSecret-7q2z8x")
	if !shareA2.HasPassword || !shareB2.HasPassword {
		t.Fatal("expected both shares to report HasPassword=true")
	}
	storedA2, err := s.st.Share.GetByHash(shareA2.Hash)
	if err != nil {
		t.Fatalf("load stored alice pw share: %v", err)
	}
	storedB2, err := s.st.Share.GetByHash(shareB2.Hash)
	if err != nil {
		t.Fatalf("load stored bob pw share: %v", err)
	}

	// 13-14. Revoke the password shares.
	rec = s.do(http.MethodDelete, "/api/share/"+shareA2.Hash, s.aliceToken, "audit-rid-12", "")
	s.expectStatus(rec, http.StatusNoContent, "alice revoke pw share")
	want = append(want, auditExpect{"audit-rid-12", "alice", "share_revoke", "/pwshare.txt", "", 1})

	rec = s.do(http.MethodDelete, "/api/share/"+shareB2.Hash, s.bobToken, "audit-rid-13", "")
	s.expectStatus(rec, http.StatusNoContent, "bob revoke pw share")
	want = append(want, auditExpect{"audit-rid-13", "bob", "share_revoke", "/b-pwshare.txt", "", 1})

	// Failure attempts against the resource API: none may be recorded.
	rec = s.do(http.MethodDelete, "/api/resources/does-not-exist.txt", s.aliceToken, "audit-rid-neg-2", "")
	s.expectStatus(rec, http.StatusNotFound, "delete missing file")

	rec = s.do(http.MethodDelete, "/api/resources/", s.aliceToken, "audit-rid-neg-3", "")
	s.expectStatus(rec, http.StatusForbidden, "delete scope root")

	// Unauthenticated audit query is rejected.
	rec = s.do(http.MethodGet, "/api/audit?order=asc", "", "", "")
	s.expectStatus(rec, http.StatusUnauthorized, "audit without token")

	if got := s.st.Audit.Len(); got != len(want) {
		t.Fatalf("audit store len = %d, want exactly %d success entries (failures excluded)", got, len(want))
	}

	// ---- Admin sees the full interleaved stream in insertion order ----
	adminRec, all := s.queryAudit(s.adminToken, "order=asc&limit=100")
	if all.Total != len(want) || len(all.Items) != len(want) {
		t.Fatalf("admin query total=%d items=%d, want %d", all.Total, len(all.Items), len(want))
	}
	for i, w := range want {
		e := all.Items[i]
		if e.RequestID != w.requestID {
			t.Errorf("entry %d requestID = %q, want %q (action=%s user=%s)", i, e.RequestID, w.requestID, w.action, w.username)
		}
		if e.Username != w.username || e.UserID != userIDByName(s, w.username) {
			t.Errorf("entry %d operator = %q/%d, want %q/%d", i, e.Username, e.UserID, w.username, userIDByName(s, w.username))
		}
		if string(e.Action) != w.action {
			t.Errorf("entry %d action = %q, want %q", i, e.Action, w.action)
		}
		if e.Path != w.path {
			t.Errorf("entry %d path = %q, want %q", i, e.Path, w.path)
		}
		if e.Destination != w.destination {
			t.Errorf("entry %d destination = %q, want %q", i, e.Destination, w.destination)
		}
		if e.Affected != w.affected {
			t.Errorf("entry %d affected = %d, want %d (path=%s)", i, e.Affected, w.affected, w.path)
		}
		if e.Result != "success" || e.ID != uint64(i+1) {
			t.Errorf("entry %d bad result/id: result=%q id=%d", i, e.Result, e.ID)
		}
		if e.Time.IsZero() {
			t.Errorf("entry %d missing timestamp", i)
		}
	}

	// The raw audit JSON must not contain credentials, share secrets or
	// auth tokens.
	rawAudit := adminRec.Body.String()
	for _, secret := range []string{
		"AliceSecret-9f3k2q", "BobSecret-7q2z8x",
		storedA2.PasswordHash, storedB2.PasswordHash,
		storedA2.Token, storedB2.Token,
		s.aliceToken, s.bobToken, s.adminToken,
	} {
		if secret != "" && strings.Contains(rawAudit, secret) {
			t.Errorf("audit response leaks sensitive value %q", truncateForLog(secret))
		}
	}
	if strings.Contains(rawAudit, "password") || strings.Contains(strings.ToLower(rawAudit), "token") {
		// The Entry schema has no password/token fields; flag any such key.
		t.Errorf("audit JSON contains password/token field: %s", rawAudit)
	}

	// ---- Admin filters by user ----
	_, aliceOnly := s.queryAudit(s.adminToken, fmt.Sprintf("userID=%d&order=asc", s.alice.ID))
	if aliceOnly.Total != 5 {
		t.Fatalf("admin filter userID=alice total=%d, want 5", aliceOnly.Total)
	}
	for _, e := range aliceOnly.Items {
		if e.UserID != s.alice.ID {
			t.Errorf("user filter returned %s of user %d", e.RequestID, e.UserID)
		}
	}

	_, bobByName := s.queryAudit(s.adminToken, "username=bob&order=asc")
	if bobByName.Total != 4 {
		t.Fatalf("admin filter username=bob total=%d, want 4", bobByName.Total)
	}

	// Non-numeric user filter is treated as username.
	_, aliceByName := s.queryAudit(s.adminToken, "user=alice&order=asc")
	if aliceByName.Total != 5 {
		t.Fatalf("admin user=alice total=%d, want 5", aliceByName.Total)
	}

	// ---- Admin filters by action (including alias normalization) ----
	_, deletes := s.queryAudit(s.adminToken, "action=delete&order=asc")
	if deletes.Total != 2 || deletes.Items[0].Path != "/deltree" || deletes.Items[0].Affected != 4 ||
		deletes.Items[1].Path != "/bdeltree" || deletes.Items[1].Affected != 4 {
		t.Fatalf("delete filter unexpected: %+v", deletes.Items)
	}

	_, revokes := s.queryAudit(s.adminToken, "action=share_revoke&order=asc")
	if revokes.Total != 4 {
		t.Fatalf("share_revoke filter total=%d, want 4", revokes.Total)
	}

	_, renameAlias := s.queryAudit(s.adminToken, "action=rename&order=asc")
	if renameAlias.Total != 3 { // two file moves + one recursive dir move
		t.Fatalf("action=rename alias total=%d, want 3", renameAlias.Total)
	}

	// ---- Time window filtering ----
	now := time.Now()
	timeQuery := func(start, end time.Time) string {
		v := url.Values{}
		if !start.IsZero() {
			v.Set("start", start.Format(time.RFC3339Nano))
		}
		if !end.IsZero() {
			v.Set("end", end.Format(time.RFC3339Nano))
		}
		v.Set("order", "asc")
		return v.Encode()
	}
	_, windowResp := s.queryAudit(s.adminToken, timeQuery(now.Add(-time.Hour), now.Add(time.Hour)))
	if windowResp.Total != len(want) {
		t.Fatalf("time window total=%d, want %d", windowResp.Total, len(want))
	}
	_, futureStart := s.queryAudit(s.adminToken, timeQuery(now.Add(time.Hour), time.Time{}))
	if futureStart.Total != 0 {
		t.Fatalf("future start total=%d, want 0", futureStart.Total)
	}
	_, pastEnd := s.queryAudit(s.adminToken, timeQuery(time.Time{}, now.Add(-time.Hour)))
	if pastEnd.Total != 0 {
		t.Fatalf("past end total=%d, want 0", pastEnd.Total)
	}

	// Unix-second time params are accepted too.
	unixQ := url.Values{}
	unixQ.Set("start", fmt.Sprintf("%d", now.Add(-time.Hour).Unix()))
	unixQ.Set("end", fmt.Sprintf("%d", now.Add(time.Hour).Unix()))
	unixQ.Set("order", "asc")
	_, unixResp := s.queryAudit(s.adminToken, unixQ.Encode())
	if unixResp.Total != len(want) {
		t.Fatalf("unix time window total=%d, want %d", unixResp.Total, len(want))
	}

	// ---- Bounded paging and default newest-first ordering ----
	_, firstPage := s.queryAudit(s.adminToken, "limit=3") // default order=desc
	if firstPage.Total != len(want) || len(firstPage.Items) != 3 {
		t.Fatalf("first page total=%d len=%d", firstPage.Total, len(firstPage.Items))
	}
	if firstPage.Items[0].ID != uint64(len(want)) || firstPage.Items[2].ID != uint64(len(want)-2) {
		t.Fatalf("default desc page ids = %d,%d,%d, want %d..%d",
			firstPage.Items[0].ID, firstPage.Items[1].ID, firstPage.Items[2].ID, len(want), len(want)-2)
	}
	_, secondPage := s.queryAudit(s.adminToken, "limit=3&offset=3&order=asc")
	if len(secondPage.Items) != 3 || secondPage.Items[0].ID != 4 || secondPage.Items[2].ID != 6 {
		t.Fatalf("offset page ids = %d,%d,%d, want 4,5,6",
			secondPage.Items[0].ID, secondPage.Items[1].ID, secondPage.Items[2].ID)
	}
	_, bigLimit := s.queryAudit(s.adminToken, "limit=999999&order=asc")
	if bigLimit.Limit != audit.MaxLimit || len(bigLimit.Items) != len(want) {
		t.Fatalf("limit clamp: limit=%d len=%d", bigLimit.Limit, len(bigLimit.Items))
	}

	// ---- Ordinary users can only read their own records ----
	_, aliceView := s.queryAudit(s.aliceToken, "order=asc&limit=100")
	if aliceView.Total != 5 {
		t.Fatalf("alice self view total=%d, want 5", aliceView.Total)
	}
	for _, e := range aliceView.Items {
		if e.UserID != s.alice.ID {
			t.Fatalf("PERMISSION: alice saw bob's entry %s (user %d)", e.RequestID, e.UserID)
		}
	}

	// Alice tries to filter by Bob's id/username; the server must ignore the
	// filter and keep scoping to Alice.
	_, aliceProbeID := s.queryAudit(s.aliceToken, fmt.Sprintf("userID=%d&order=asc", s.bob.ID))
	if aliceProbeID.Total != 5 {
		t.Fatalf("alice userID=bob probe total=%d, want forced self scope 5", aliceProbeID.Total)
	}
	_, aliceProbeName := s.queryAudit(s.aliceToken, "username=bob&order=asc")
	if aliceProbeName.Total != 5 {
		t.Fatalf("alice username=bob probe total=%d, want forced self scope 5", aliceProbeName.Total)
	}

	_, bobView := s.queryAudit(s.bobToken, "order=asc&limit=100")
	if bobView.Total != 4 {
		t.Fatalf("bob self view total=%d, want 4", bobView.Total)
	}
	for _, e := range bobView.Items {
		if e.UserID != s.bob.ID {
			t.Fatalf("PERMISSION: bob saw alice's entry %s (user %d)", e.RequestID, e.UserID)
		}
	}

	// A request without a client request id gets a server-generated one and
	// the header is echoed.
	rec = s.do(http.MethodGet, "/api/audit", s.adminToken, "", "")
	if rid := rec.Header().Get(requestIDHeader); !strings.HasPrefix(rid, "fb-") {
		t.Fatalf("server-generated request id header = %q, want fb- prefix", rid)
	}
}

func userIDByName(s *auditScenario, name string) uint {
	switch name {
	case "admin":
		return s.admin.ID
	case "alice":
		return s.alice.ID
	case "bob":
		return s.bob.ID
	}
	return 0
}

func truncateForLog(s string) string {
	if len(s) > 12 {
		return s[:12] + "..."
	}
	return s
}
