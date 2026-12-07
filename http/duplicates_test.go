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
	"testing"
	"testing/fstest"

	"github.com/filebrowser/filebrowser/v2/diskcache"
	"github.com/filebrowser/filebrowser/v2/duplicates"
	"github.com/filebrowser/filebrowser/v2/settings"
	"github.com/filebrowser/filebrowser/v2/users"
)

// dupFixture builds a user scope with the three semantic fixtures required by
// the task's verification matrix: same content under different names, same
// name under different directories with different content, and an unrelated
// unique file.
func dupFixture(t *testing.T, scope string) {
	t.Helper()
	mustWrite := func(rel, content string) {
		t.Helper()
		p := filepath.Join(scope, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", rel, err)
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatalf("write %s: %v", rel, err)
		}
	}
	mustWrite("photos/alpha.jpg", "http-shared-content-bytes-0001")
	mustWrite("photos/renamed-copy.jpg", "http-shared-content-bytes-0001")
	mustWrite("docs/notes.txt", "same-name-content-dir-one")
	mustWrite("archive/notes.txt", "same-name-content-dir-two")
	mustWrite("docs/unique.txt", "nothing-else-has-this")
}

func dupJSONCall(t *testing.T, h http.Handler, method, target, token string, body any) *httptest.ResponseRecorder {
	t.Helper()
	var reader io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			t.Fatalf("marshal body: %v", err)
		}
		reader = bytes.NewReader(b)
	}
	req := httptest.NewRequest(method, target, reader)
	if token != "" {
		req.Header.Set("X-Auth", token)
	}
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func dupDecode[T any](t *testing.T, rec *httptest.ResponseRecorder) T {
	t.Helper()
	var out T
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("decode response %q: %v", rec.Body.String(), err)
	}
	return out
}

func dupFullPerm() users.Permissions {
	return users.Permissions{Admin: true, Delete: true, Download: true, Create: true, Modify: true, Rename: true}
}

// End-to-end through the same handle() harness the rest of the HTTP tests use:
// scan previews real paths and reclaimable bytes, then confirm with an
// explicit keeper deletes exactly the other copy.
func TestDuplicatesHTTPScanPreviewAndConfirm(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	scope := filepath.Join(root, "user")
	if err := os.MkdirAll(scope, 0o755); err != nil {
		t.Fatal(err)
	}
	dupFixture(t, scope)

	key := []byte("dup-http-test-key")
	perm := dupFullPerm()
	st := scopedUserStorage(t, scope, perm, key)
	token := signToken(t, perm, key)
	plans := duplicates.NewPlanStore()

	scanH := handle(duplicatesScanHandler(plans), "", st, &settings.Server{})
	rec := dupJSONCall(t, scanH, http.MethodPost, "/duplicates/scan", token, map[string]any{"path": "/"})
	if rec.Code != http.StatusOK {
		t.Fatalf("scan status = %d body=%q", rec.Code, rec.Body.String())
	}
	scanResp := dupDecode[duplicatesScanResponse](t, rec)
	if scanResp.PlanID == "" {
		t.Fatal("scan response missing planId")
	}
	if len(scanResp.Report.Groups) != 1 {
		t.Fatalf("want 1 group (shared pair only; same-name notes differ), got %d: %+v",
			len(scanResp.Report.Groups), scanResp.Report.Groups)
	}
	g := scanResp.Report.Groups[0]
	got := map[string]bool{}
	for _, e := range g.Entries {
		got[e.Path] = true
	}
	if !got["/photos/alpha.jpg"] || !got["/photos/renamed-copy.jpg"] {
		t.Fatalf("preview paths wrong: %v", got)
	}
	if g.ReclaimableBytes != int64(len("http-shared-content-bytes-0001")) {
		t.Errorf("reclaimable = %d, want %d", g.ReclaimableBytes, len("http-shared-content-bytes-0001"))
	}
	// The same-name/different-content notes must not be in the group.
	for _, e := range g.Entries {
		if e.Name == "notes.txt" {
			t.Fatalf("same-name different-content file leaked into group: %s", e.Path)
		}
	}

	confirmH := handle(duplicatesConfirmHandler(plans, diskcache.NewNoOp()), "", st, &settings.Server{})
	rec2 := dupJSONCall(t, confirmH, http.MethodPost, "/duplicates/confirm", token, map[string]any{
		"planId": scanResp.PlanID,
		"keep":   map[string]string{g.ID: "/photos/alpha.jpg"},
	})
	if rec2.Code != http.StatusOK {
		t.Fatalf("confirm status = %d body=%q", rec2.Code, rec2.Body.String())
	}
	confirmResp := dupDecode[duplicatesConfirmResponse](t, rec2)
	res := confirmResp.Result
	if res.DeletedCount != 1 || res.FailedCount != 0 {
		t.Fatalf("confirm counts = deleted %d skipped %d failed %d: %+v",
			res.DeletedCount, res.SkippedCount, res.FailedCount, res.Groups)
	}
	if _, err := os.Stat(filepath.Join(scope, "photos", "alpha.jpg")); err != nil {
		t.Errorf("keeper alpha.jpg missing: %v", err)
	}
	if _, err := os.Stat(filepath.Join(scope, "photos", "renamed-copy.jpg")); !os.IsNotExist(err) {
		t.Errorf("renamed-copy.jpg should have been deleted, stat err=%v", err)
	}
	// The same-name notes and the unique file are untouched.
	for _, rel := range []string{"docs/notes.txt", "archive/notes.txt", "docs/unique.txt"} {
		if _, err := os.Stat(filepath.Join(scope, rel)); err != nil {
			t.Errorf("unrelated fixture %s missing: %v", rel, err)
		}
	}
}

// A file replaced after the preview (but before confirm) must not be deleted
// through the HTTP flow; the per-item result reports the skip and the new
// content stays on disk.
func TestDuplicatesHTTPConfirmSkipsReplacedFile(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	scope := filepath.Join(root, "user")
	if err := os.MkdirAll(scope, 0o755); err != nil {
		t.Fatal(err)
	}
	const original = "http-race-content-AAAA"
	const replaced = "http-race-content-BBBB" // same length, different bytes
	for _, rel := range []string{"race/keep.txt", "race/target.txt"} {
		p := filepath.Join(scope, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(original), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	key := []byte("dup-race-key")
	perm := dupFullPerm()
	st := scopedUserStorage(t, scope, perm, key)
	token := signToken(t, perm, key)
	plans := duplicates.NewPlanStore()
	scanH := handle(duplicatesScanHandler(plans), "", st, &settings.Server{})
	rec := dupJSONCall(t, scanH, http.MethodPost, "/duplicates/scan", token, map[string]any{})
	if rec.Code != http.StatusOK {
		t.Fatalf("scan: %d %s", rec.Code, rec.Body.String())
	}
	scanResp := dupDecode[duplicatesScanResponse](t, rec)
	g := scanResp.Report.Groups[0]

	// Concurrent-style replacement after preview: same path, same length,
	// new bytes (in-place rewrite keeps the inode; the digest gate catches it).
	if err := os.WriteFile(filepath.Join(scope, "race", "target.txt"), []byte(replaced), 0o644); err != nil {
		t.Fatal(err)
	}

	confirmH := handle(duplicatesConfirmHandler(plans, diskcache.NewNoOp()), "", st, &settings.Server{})
	rec2 := dupJSONCall(t, confirmH, http.MethodPost, "/duplicates/confirm", token, map[string]any{
		"planId": scanResp.PlanID,
		"keep":   map[string]string{g.ID: "/race/keep.txt"},
	})
	if rec2.Code != http.StatusOK {
		t.Fatalf("confirm: %d %s", rec2.Code, rec2.Body.String())
	}
	resp := dupDecode[duplicatesConfirmResponse](t, rec2)
	var target *duplicates.ItemResult
	for _, gr := range resp.Result.Groups {
		for i := range gr.Items {
			if gr.Items[i].Path == "/race/target.txt" {
				target = &gr.Items[i]
			}
		}
	}
	if target == nil {
		t.Fatalf("missing target outcome: %+v", resp.Result)
	}
	if target.Status != duplicates.StatusSkipped {
		t.Fatalf("replaced target status=%s reason=%s want skipped", target.Status, target.Reason)
	}
	if target.Reason != duplicates.ReasonDigestChanged && target.Reason != duplicates.ReasonIdentityChanged {
		t.Errorf("unexpected skip reason %q", target.Reason)
	}
	got, err := os.ReadFile(filepath.Join(scope, "race", "target.txt"))
	if err != nil {
		t.Fatalf("replaced target vanished: %v", err)
	}
	if string(got) != replaced {
		t.Fatalf("replacement content not preserved: %q", got)
	}
	if _, err := os.Stat(filepath.Join(scope, "race", "keep.txt")); err != nil {
		t.Fatalf("keeper damaged: %v", err)
	}
}

// Authentication and the Delete-permission gate are enforced at the HTTP
// boundary.
func TestDuplicatesHTTPAuthAndPermissionGate(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	scope := filepath.Join(root, "user")
	if err := os.MkdirAll(scope, 0o755); err != nil {
		t.Fatal(err)
	}
	dupFixture(t, scope)
	key := []byte("dup-perm-key")

	// Unauthenticated request is rejected by withUser.
	st := scopedUserStorage(t, scope, dupFullPerm(), key)
	plans := duplicates.NewPlanStore()
	scanH := handle(duplicatesScanHandler(plans), "", st, &settings.Server{})
	rec := dupJSONCall(t, scanH, http.MethodPost, "/duplicates/scan", "", map[string]any{})
	if rec.Code != http.StatusUnauthorized {
		t.Errorf("anonymous scan status = %d, want 401", rec.Code)
	}

	// A user without Delete may preview but may not confirm.
	readOnlyPerm := users.Permissions{Download: true}
	stRO := scopedUserStorage(t, scope, readOnlyPerm, key)
	tokenRO := signToken(t, readOnlyPerm, key)
	scanHRO := handle(duplicatesScanHandler(plans), "", stRO, &settings.Server{})
	rec = dupJSONCall(t, scanHRO, http.MethodPost, "/duplicates/scan", tokenRO, map[string]any{})
	if rec.Code != http.StatusOK {
		t.Fatalf("read-only user scan status = %d body=%q", rec.Code, rec.Body.String())
	}
	scanResp := dupDecode[duplicatesScanResponse](t, rec)

	confirmHRO := handle(duplicatesConfirmHandler(plans, diskcache.NewNoOp()), "", stRO, &settings.Server{})
	rec = dupJSONCall(t, confirmHRO, http.MethodPost, "/duplicates/confirm", tokenRO, map[string]any{
		"planId": scanResp.PlanID,
		"keep":   map[string]string{scanResp.Report.Groups[0].ID: "/photos/alpha.jpg"},
	})
	if rec.Code != http.StatusForbidden {
		t.Errorf("no-Delete confirm status = %d, want 403", rec.Code)
	}
	if _, err := os.Stat(filepath.Join(scope, "photos", "renamed-copy.jpg")); err != nil {
		t.Errorf("403 must not delete anything: %v", err)
	}
}

// Request validation and plan lookup errors map to sensible HTTP statuses.
func TestDuplicatesHTTPValidationAndUnknownPlan(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	scope := filepath.Join(root, "user")
	if err := os.MkdirAll(scope, 0o755); err != nil {
		t.Fatal(err)
	}
	dupFixture(t, scope)
	key := []byte("dup-validation-key")
	perm := dupFullPerm()
	st := scopedUserStorage(t, scope, perm, key)
	token := signToken(t, perm, key)
	plans := duplicates.NewPlanStore()

	scanH := handle(duplicatesScanHandler(plans), "", st, &settings.Server{})
	rec := dupJSONCall(t, scanH, http.MethodPost, "/duplicates/scan", token, map[string]any{"algorithm": "bogus"})
	if rec.Code != http.StatusBadRequest {
		t.Errorf("bad algorithm status = %d, want 400", rec.Code)
	}
	// Truly malformed JSON body (sent verbatim, not re-marshaled).
	rawReq := httptest.NewRequest(http.MethodPost, "/duplicates/scan", bytes.NewReader([]byte(`{not-json`)))
	rawReq.Header.Set("X-Auth", token)
	rawReq.Header.Set("Content-Type", "application/json")
	rawRec := httptest.NewRecorder()
	scanH.ServeHTTP(rawRec, rawReq)
	if rawRec.Code != http.StatusBadRequest {
		t.Errorf("malformed JSON status = %d, want 400 body=%q", rawRec.Code, rawRec.Body.String())
	}

	confirmH := handle(duplicatesConfirmHandler(plans, diskcache.NewNoOp()), "", st, &settings.Server{})
	rec = dupJSONCall(t, confirmH, http.MethodPost, "/duplicates/confirm", token, map[string]any{"planId": "missing-plan"})
	if rec.Code != http.StatusNotFound {
		t.Errorf("unknown plan status = %d, want 404", rec.Code)
	}
	rec = dupJSONCall(t, confirmH, http.MethodPost, "/duplicates/confirm", token, map[string]any{})
	if rec.Code != http.StatusBadRequest {
		t.Errorf("empty confirm status = %d, want 400", rec.Code)
	}
}

// A stateless confirm that echoes the preview report (no planId) is accepted
// and still goes through full re-verification.
func TestDuplicatesHTTPInlineReportConfirm(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	scope := filepath.Join(root, "user")
	if err := os.MkdirAll(scope, 0o755); err != nil {
		t.Fatal(err)
	}
	dupFixture(t, scope)
	key := []byte("dup-inline-key")
	perm := dupFullPerm()
	st := scopedUserStorage(t, scope, perm, key)
	token := signToken(t, perm, key)
	plans := duplicates.NewPlanStore()

	scanH := handle(duplicatesScanHandler(plans), "", st, &settings.Server{})
	rec := dupJSONCall(t, scanH, http.MethodPost, "/duplicates/scan", token, map[string]any{})
	scanResp := dupDecode[duplicatesScanResponse](t, rec)

	confirmH := handle(duplicatesConfirmHandler(plans, diskcache.NewNoOp()), "", st, &settings.Server{})
	// Echo the report verbatim and omit keep: the deterministic suggested
	// keeper (/photos/alpha.jpg, shallowest+shortest) is retained.
	rec2 := dupJSONCall(t, confirmH, http.MethodPost, "/duplicates/confirm", token, map[string]any{
		"report": scanResp.Report,
	})
	if rec2.Code != http.StatusOK {
		t.Fatalf("inline confirm status = %d body=%q", rec2.Code, rec2.Body.String())
	}
	resp := dupDecode[duplicatesConfirmResponse](t, rec2)
	if resp.Result.DeletedCount != 1 {
		t.Fatalf("inline confirm deleted=%d: %+v", resp.Result.DeletedCount, resp.Result.Groups)
	}
	if _, err := os.Stat(filepath.Join(scope, "photos", "alpha.jpg")); err != nil {
		t.Errorf("suggested keeper alpha.jpg missing: %v", err)
	}
	if _, err := os.Stat(filepath.Join(scope, "photos", "renamed-copy.jpg")); !os.IsNotExist(err) {
		t.Errorf("renamed copy should be gone: %v", err)
	}
}

// Smoke test through the real mux built by NewHandler, verifying the routes
// are registered under /api and the shared server-side PlanStore wires
// scan -> confirm end to end.
func TestDuplicatesHTTPRoutesRegisteredOnRouter(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	scope := filepath.Join(root, "user")
	if err := os.MkdirAll(scope, 0o755); err != nil {
		t.Fatal(err)
	}
	dupFixture(t, scope)
	key := []byte("dup-router-key")
	perm := dupFullPerm()
	st := scopedUserStorage(t, scope, perm, key)
	token := signToken(t, perm, key)

	uploadCache, err := NewUploadCache("")
	if err != nil {
		t.Fatal(err)
	}
	router, err := NewHandler(nil, diskcache.NewNoOp(), uploadCache, st, &settings.Server{}, fstest.MapFS{})
	if err != nil {
		t.Fatalf("NewHandler: %v", err)
	}

	rec := dupJSONCall(t, router, http.MethodPost, "/api/duplicates/scan", token, map[string]any{"path": "/"})
	if rec.Code != http.StatusOK {
		t.Fatalf("router scan status = %d body=%q", rec.Code, rec.Body.String())
	}
	scanResp := dupDecode[duplicatesScanResponse](t, rec)
	if scanResp.PlanID == "" || len(scanResp.Report.Groups) != 1 {
		t.Fatalf("router scan response unexpected: %+v", scanResp)
	}

	rec2 := dupJSONCall(t, router, http.MethodPost, "/api/duplicates/confirm", token, map[string]any{
		"planId": scanResp.PlanID,
		"keep":   map[string]string{scanResp.Report.Groups[0].ID: "/photos/alpha.jpg"},
	})
	if rec2.Code != http.StatusOK {
		t.Fatalf("router confirm status = %d body=%q", rec2.Code, rec2.Body.String())
	}
	resp := dupDecode[duplicatesConfirmResponse](t, rec2)
	if resp.Result.DeletedCount != 1 {
		t.Fatalf("router confirm deleted=%d: %+v", resp.Result.DeletedCount, resp.Result.Groups)
	}
}

// The batch confirm routes each verified removal through the runner's delete
// hooks, so a configured after_delete command runs for every deleted duplicate
// (here it drops a marker file via sh).
func TestDuplicatesHTTPConfirmRunsDeleteHook(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	scope := filepath.Join(root, "user")
	if err := os.MkdirAll(scope, 0o755); err != nil {
		t.Fatal(err)
	}
	const content = "hook-integration-duplicate-content"
	for _, rel := range []string{"h/keep.txt", "h/drop.txt"} {
		p := filepath.Join(scope, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	marker := filepath.Join(root, "after-delete-marker")

	key := []byte("dup-hook-key")
	perm := dupFullPerm()
	st := scopedUserStorage(t, scope, perm, key)
	if err := st.Settings.Save(&settings.Settings{
		Key: key,
		Commands: map[string][]string{
			"after_delete": {fmt.Sprintf(`sh -c "touch %s"`, marker)},
		},
	}); err != nil {
		t.Fatal(err)
	}
	token := signToken(t, perm, key)
	plans := duplicates.NewPlanStore()
	srv := &settings.Server{EnableExec: true}

	scanH := handle(duplicatesScanHandler(plans), "", st, srv)
	rec := dupJSONCall(t, scanH, http.MethodPost, "/duplicates/scan", token, map[string]any{})
	if rec.Code != http.StatusOK {
		t.Fatalf("scan status = %d body=%q", rec.Code, rec.Body.String())
	}
	scanResp := dupDecode[duplicatesScanResponse](t, rec)

	confirmH := handle(duplicatesConfirmHandler(plans, diskcache.NewNoOp()), "", st, srv)
	rec2 := dupJSONCall(t, confirmH, http.MethodPost, "/duplicates/confirm", token, map[string]any{
		"planId": scanResp.PlanID,
		"keep":   map[string]string{scanResp.Report.Groups[0].ID: "/h/keep.txt"},
	})
	if rec2.Code != http.StatusOK {
		t.Fatalf("confirm status = %d body=%q", rec2.Code, rec2.Body.String())
	}
	resp := dupDecode[duplicatesConfirmResponse](t, rec2)
	if resp.Result.DeletedCount != 1 {
		t.Fatalf("deleted=%d result=%+v", resp.Result.DeletedCount, resp.Result.Groups)
	}
	if _, err := os.Stat(marker); err != nil {
		t.Errorf("after_delete hook marker missing: %v", err)
	}
	if _, err := os.Stat(filepath.Join(scope, "h", "drop.txt")); !os.IsNotExist(err) {
		t.Errorf("h/drop.txt should have been removed, stat err=%v", err)
	}
	if _, err := os.Stat(filepath.Join(scope, "h", "keep.txt")); err != nil {
		t.Errorf("h/keep.txt should remain: %v", err)
	}
}
