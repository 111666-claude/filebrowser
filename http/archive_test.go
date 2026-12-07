package fbhttp

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/fstest"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/spf13/afero"

	"github.com/filebrowser/filebrowser/v2/archivetask"
	"github.com/filebrowser/filebrowser/v2/diskcache"
	"github.com/filebrowser/filebrowser/v2/files"
	"github.com/filebrowser/filebrowser/v2/img"
	"github.com/filebrowser/filebrowser/v2/settings"
	"github.com/filebrowser/filebrowser/v2/storage"
	"github.com/filebrowser/filebrowser/v2/users"
)

// blockingHook is a deterministic EntryHook: when armed, the first worker
// entry blocks until the test releases it or the task context is canceled.
type blockingHook struct {
	active      atomic.Bool
	entered     chan struct{}
	release     chan struct{}
	enteredOnce sync.Once
	releaseOnce sync.Once
}

func newBlockingHook() *blockingHook {
	return &blockingHook{
		entered: make(chan struct{}),
		release: make(chan struct{}),
	}
}

func (h *blockingHook) Hook(ctx context.Context, _ *archivetask.Task, _ int, _ archivetask.Entry) error {
	if !h.active.Load() {
		return nil
	}
	h.enteredOnce.Do(func() { close(h.entered) })
	select {
	case <-h.release:
		h.active.Store(false)
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (h *blockingHook) Arm()    { h.active.Store(true) }
func (h *blockingHook) Disarm() { h.active.Store(false) }
func (h *blockingHook) WaitEntered(t *testing.T) {
	t.Helper()
	select {
	case <-h.entered:
	case <-time.After(10 * time.Second):
		t.Fatal("worker never reached the blocking hook")
	}
}
func (h *blockingHook) Release() {
	h.releaseOnce.Do(func() { close(h.release) })
}

type archiveEnv struct {
	t     *testing.T
	root  string
	scope string
	dir   string
	st    *storage.Storage
	key   []byte
	token string
	perm  users.Permissions
	hook  *blockingHook
	mgr   *archivetask.Manager
	h     http.Handler
	rawH  http.Handler
}

func archiveLoadUser(st *storage.Storage) func(uint) (*archivetask.FsUser, error) {
	return func(id uint) (*archivetask.FsUser, error) {
		u, err := st.Users.Get("", false, id)
		if err != nil {
			return nil, err
		}
		return &archivetask.FsUser{ID: u.ID, Download: u.Perm.Download, Fs: u.Fs}, nil
	}
}

func newArchiveEnv(t *testing.T, perm users.Permissions, tweak ...func(*archivetask.Config)) *archiveEnv {
	t.Helper()
	root := t.TempDir()
	scope := filepath.Join(root, "user")
	if err := os.MkdirAll(scope, 0o755); err != nil {
		t.Fatal(err)
	}
	key := []byte("test-signing-key")
	st := scopedUserStorage(t, scope, perm, key)
	token := signToken(t, perm, key)
	dir := filepath.Join(root, "archive-artifacts")
	hook := newBlockingHook()

	cfg := archivetask.Config{
		Store:         st.ArchiveTasks,
		Dir:           dir,
		TTL:           time.Hour,
		SweepInterval: time.Hour,
		EntryHook:     hook.Hook,
		LoadUser:      archiveLoadUser(st),
	}
	for _, fn := range tweak {
		fn(&cfg)
	}
	mgr, err := archivetask.NewManager(cfg)
	if err != nil {
		t.Fatalf("new manager: %v", err)
	}
	t.Cleanup(func() { _ = mgr.Close() })

	h := handle(archiveTaskHandler(mgr), "", st, &settings.Server{})
	// The legacy synchronous download endpoint, mounted exactly as in
	// NewHandler, for compatibility assertions.
	rawH := handle(rawHandler, "/api/raw", st, &settings.Server{})
	return &archiveEnv{
		t: t, root: root, scope: scope, dir: dir, st: st, key: key,
		token: token, perm: perm, hook: hook, mgr: mgr, h: h, rawH: rawH,
	}
}

func (e *archiveEnv) writeFiles(dir string, files map[string]string) {
	e.t.Helper()
	full := filepath.Join(e.scope, dir)
	if err := os.MkdirAll(full, 0o755); err != nil {
		e.t.Fatal(err)
	}
	for name, content := range files {
		p := filepath.Join(full, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			e.t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			e.t.Fatal(err)
		}
	}
}

// do performs an in-process HTTP request against the archive handler.
func (e *archiveEnv) do(method, target string, body any, token string) *httptest.ResponseRecorder {
	return e.doOn(e.h, method, target, body, token)
}

// doOn performs the request against an arbitrary handler (e.g. the legacy
// rawHandler mounted with its strip prefix).
func (e *archiveEnv) doOn(h http.Handler, method, target string, body any, token string) *httptest.ResponseRecorder {
	e.t.Helper()
	var rdr io.Reader = http.NoBody
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			e.t.Fatal(err)
		}
		rdr = bytes.NewReader(b)
	}
	req := httptest.NewRequest(method, target, rdr)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if token != "" {
		req.Header.Set("X-Auth", token)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func decodeArchiveView(t *testing.T, rec *httptest.ResponseRecorder) archiveTaskView {
	t.Helper()
	var v archiveTaskView
	if err := json.Unmarshal(rec.Body.Bytes(), &v); err != nil {
		t.Fatalf("decode task JSON: %v (body=%s)", err, rec.Body.String())
	}
	return v
}

func (e *archiveEnv) createTask(body map[string]any, token string) (archiveTaskView, int) {
	e.t.Helper()
	rec := e.do(http.MethodPost, "/api/archives", body, token)
	if rec.Code != http.StatusCreated && rec.Code != http.StatusOK {
		e.t.Fatalf("create task: status=%d body=%s", rec.Code, rec.Body.String())
	}
	return decodeArchiveView(e.t, rec), rec.Code
}

func (e *archiveEnv) getTask(id, token string) archiveTaskView {
	e.t.Helper()
	rec := e.do(http.MethodGet, "/api/archives/"+id, nil, token)
	if rec.Code != http.StatusOK {
		e.t.Fatalf("get task %s: status=%d body=%s", id, rec.Code, rec.Body.String())
	}
	return decodeArchiveView(e.t, rec)
}

// waitForStatus polls the status endpoint until want is reached or a terminal
// failure/cancel is observed.
func (e *archiveEnv) waitForStatus(id string, want archivetask.Status, timeout time.Duration) archiveTaskView {
	e.t.Helper()
	deadline := time.Now().Add(timeout)
	var last archiveTaskView
	for time.Now().Before(deadline) {
		last = e.getTask(id, e.token)
		if last.Status == want {
			return last
		}
		if last.Status == archivetask.StatusFailed || last.Status == archivetask.StatusCanceled {
			e.t.Fatalf("task %s reached terminal %s: %s", id, last.Status, last.Error)
		}
		time.Sleep(5 * time.Millisecond)
	}
	e.t.Fatalf("timed out waiting for status %q (last=%q processed=%d/%d err=%q)",
		want, last.Status, last.Processed, last.Total, last.Error)
	return last
}

// waitForTerminal waits for failed/canceled/expired and returns the view.
func (e *archiveEnv) waitForTerminal(id string, timeout time.Duration) archiveTaskView {
	e.t.Helper()
	deadline := time.Now().Add(timeout)
	var last archiveTaskView
	for time.Now().Before(deadline) {
		last = e.getTask(id, e.token)
		switch last.Status {
		case archivetask.StatusFailed, archivetask.StatusCanceled, archivetask.StatusExpired:
			return last
		}
		time.Sleep(5 * time.Millisecond)
	}
	e.t.Fatalf("timed out waiting for terminal status (last=%q err=%q)", last.Status, last.Error)
	return last
}

func assertZipFiles(t *testing.T, data []byte, want map[string]string) {
	t.Helper()
	zr, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		t.Fatalf("open ZIP: %v", err)
	}
	got := map[string]string{}
	var names []string
	for _, f := range zr.File {
		if strings.HasSuffix(f.Name, "/") {
			continue // explicit directory entries
		}
		names = append(names, f.Name)
		rc, err := f.Open()
		if err != nil {
			t.Fatalf("open zip entry %q: %v", f.Name, err)
		}
		b, err := io.ReadAll(rc)
		_ = rc.Close()
		if err != nil {
			t.Fatalf("read zip entry %q: %v", f.Name, err)
		}
		got[f.Name] = string(b)
	}
	if len(got) != len(want) {
		t.Fatalf("ZIP has %d file entries %v, want %d %v", len(got), names, len(want), keysOf(want))
	}
	for name, content := range want {
		if got[name] != content {
			t.Errorf("ZIP entry %q content = %q, want %q", name, got[name], content)
		}
	}
}

func keysOf(m map[string]string) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}

func globArtifacts(t *testing.T, dir string) []string {
	t.Helper()
	matches, err := filepath.Glob(filepath.Join(dir, "*"))
	if err != nil {
		t.Fatal(err)
	}
	return matches
}

// Scenario 1: fixed three files -> task status progresses to succeeded and the
// claimed ZIP contains exactly the three frozen files with correct content.
// The legacy synchronous /api/raw download keeps working unchanged.
func TestAsyncArchiveFixedThreeFilesAndZip(t *testing.T) {
	env := newArchiveEnv(t, users.Permissions{Download: true})
	want := map[string]string{
		"a.txt": "alpha-content\n",
		"b.txt": "beta-content-longer\n",
		"c.txt": "gamma\n",
	}
	env.writeFiles("bundle", want)

	view, code := env.createTask(map[string]any{"path": "/bundle", "algo": "zip"}, env.token)
	if code != http.StatusCreated {
		t.Fatalf("first create should be 201, got %d", code)
	}
	if view.Total != 3 {
		t.Fatalf("frozen manifest total = %d, want 3", view.Total)
	}
	gotNames := []string{}
	for _, en := range view.Entries {
		if !en.IsDir {
			gotNames = append(gotNames, en.Name)
		}
	}
	if strings.Join(gotNames, ",") != "a.txt,b.txt,c.txt" {
		t.Fatalf("frozen entry names = %v", gotNames)
	}
	if view.Name != "bundle.zip" {
		t.Fatalf("archive name = %q, want bundle.zip", view.Name)
	}

	done := env.waitForStatus(view.ID, archivetask.StatusSucceeded, 10*time.Second)
	if done.Processed != 3 || done.Progress() != 1 {
		t.Fatalf("progress = %d/%d (%.2f), want 3/3 (1.0)", done.Processed, done.Total, done.Progress())
	}
	if done.ExpiresAt == nil || !done.ExpiresAt.After(time.Now()) {
		t.Fatalf("success task must carry a future expiry: %+v", done.ExpiresAt)
	}
	if done.DownloadURL != "/api/archives/"+view.ID+"/download" {
		t.Fatalf("downloadUrl = %q", done.DownloadURL)
	}
	if done.ArtifactSize <= 0 {
		t.Fatal("artifact size not recorded")
	}

	rec := env.do(http.MethodGet, "/api/archives/"+view.ID+"/download", nil, env.token)
	if rec.Code != http.StatusOK {
		t.Fatalf("claim archive: status=%d body=%s", rec.Code, rec.Body.String())
	}
	if cd := rec.Header().Get("Content-Disposition"); !strings.Contains(cd, "bundle.zip") {
		t.Fatalf("Content-Disposition = %q, want bundle.zip", cd)
	}
	if ct := rec.Header().Get("Content-Type"); ct != "application/zip" {
		t.Fatalf("Content-Type = %q", ct)
	}
	assertZipFiles(t, rec.Body.Bytes(), want)

	// Exactly one finalized artifact for the task, no temp leftovers.
	files := globArtifacts(t, env.dir)
	if len(files) != 1 || filepath.Base(files[0]) != view.ID+".zip" {
		t.Fatalf("artifact dir entries = %v, want only %s.zip", files, view.ID)
	}

	// The task is listed for its owner.
	listRec := env.do(http.MethodGet, "/api/archives", nil, env.token)
	if listRec.Code != 200 {
		t.Fatalf("list: %d %s", listRec.Code, listRec.Body.String())
	}
	var listed []archiveTaskView
	if err := json.Unmarshal(listRec.Body.Bytes(), &listed); err != nil {
		t.Fatal(err)
	}
	if len(listed) != 1 || listed[0].ID != view.ID {
		t.Fatalf("list = %+v", listed)
	}

	// Compatibility: the original synchronous archive path is unchanged.
	legacy := env.doOn(env.rawH, http.MethodGet, "/api/raw/bundle?algo=zip", nil, env.token)
	if legacy.Code != http.StatusOK {
		t.Fatalf("legacy raw archive: %d %s", legacy.Code, legacy.Body.String())
	}
	assertZipFiles(t, legacy.Body.Bytes(), want)

	single := env.doOn(env.rawH, http.MethodGet, "/api/raw/bundle/a.txt", nil, env.token)
	if single.Code != 200 || single.Body.String() != want["a.txt"] {
		t.Fatalf("legacy single file download: code=%d body=%q", single.Code, single.Body.String())
	}
}

// An empty directory is a valid manifest: the async task still succeeds and
// the claimed artifact is a well-formed (empty) ZIP, matching the synchronous
// download's behavior.
func TestAsyncArchiveEmptyDirectoryProducesEmptyZip(t *testing.T) {
	env := newArchiveEnv(t, users.Permissions{Download: true})
	if err := os.MkdirAll(filepath.Join(env.scope, "emptydir"), 0o755); err != nil {
		t.Fatal(err)
	}
	v, code := env.createTask(map[string]any{"path": "/emptydir"}, env.token)
	if code != http.StatusCreated {
		t.Fatalf("empty dir create code=%d", code)
	}
	done := env.waitForStatus(v.ID, archivetask.StatusSucceeded, 10*time.Second)
	if done.Total != 0 {
		t.Fatalf("empty manifest total=%d, want 0", done.Total)
	}
	rec := env.do(http.MethodGet, "/api/archives/"+v.ID+"/download", nil, env.token)
	if rec.Code != 200 {
		t.Fatalf("download empty archive: %d %s", rec.Code, rec.Body.String())
	}
	zr, err := zip.NewReader(bytes.NewReader(rec.Body.Bytes()), int64(rec.Body.Len()))
	if err != nil {
		t.Fatalf("empty archive is not a valid zip: %v", err)
	}
	if len(zr.File) != 0 {
		t.Fatalf("empty zip has %d entries", len(zr.File))
	}
}

// Scenario 2: a download connection dropped mid-transfer does not force a
// restart: the completed server-side archive is re-fetchable in full and
// supports Range resumes.
func TestAsyncArchiveDisconnectAndReDownload(t *testing.T) {
	env := newArchiveEnv(t, users.Permissions{Download: true})
	want := map[string]string{"one.txt": strings.Repeat("A", 5000), "two.txt": "two", "three.txt": "three"}
	env.writeFiles("netdir", want)
	view, _ := env.createTask(map[string]any{"path": "/netdir"}, env.token)
	env.waitForStatus(view.ID, archivetask.StatusSucceeded, 10*time.Second)

	ts := httptest.NewServer(env.h)
	defer ts.Close()
	base, err := url.Parse(ts.URL)
	if err != nil {
		t.Fatal(err)
	}

	// Simulate a client that reads the first bytes of the download and then
	// drops the TCP connection abruptly.
	conn, err := net.Dial("tcp", base.Host)
	if err != nil {
		t.Fatal(err)
	}
	rawReq := fmt.Sprintf(
		"GET /api/archives/%s/download HTTP/1.1\r\nHost: %s\r\nX-Auth: %s\r\nConnection: close\r\n\r\n",
		view.ID, base.Host, env.token)
	if _, err := conn.Write([]byte(rawReq)); err != nil {
		t.Fatal(err)
	}
	head := make([]byte, 4096)
	n, _ := conn.Read(head)
	_ = conn.Close()
	if n == 0 {
		t.Fatal("expected response bytes before disconnect")
	}

	// Re-fetch the whole archive over a fresh connection: it must be the
	// same complete, valid ZIP.
	req, _ := http.NewRequest(http.MethodGet, ts.URL+"/api/archives/"+view.ID+"/download", http.NoBody)
	req.Header.Set("X-Auth", env.token)
	resp, err := ts.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("re-download status = %d", resp.StatusCode)
	}
	assertZipFiles(t, body, want)

	// Range request (resume-style) is served.
	rangeReq, _ := http.NewRequest(http.MethodGet, ts.URL+"/api/archives/"+view.ID+"/download", http.NoBody)
	rangeReq.Header.Set("X-Auth", env.token)
	rangeReq.Header.Set("Range", "bytes=0-99")
	rangeResp, err := ts.Client().Do(rangeReq)
	if err != nil {
		t.Fatal(err)
	}
	rangeBody, _ := io.ReadAll(rangeResp.Body)
	_ = rangeResp.Body.Close()
	if rangeResp.StatusCode != http.StatusPartialContent {
		t.Fatalf("Range status = %d, want 206", rangeResp.StatusCode)
	}
	if len(rangeBody) != 100 {
		t.Fatalf("Range body length = %d, want 100", len(rangeBody))
	}
	if cr := rangeResp.Header.Get("Content-Range"); !strings.HasPrefix(cr, "bytes 0-99/") {
		t.Fatalf("Content-Range = %q", cr)
	}
}

// Scenario 3: one frozen item is deleted after task creation. The task must
// fail explicitly naming the missing entry; no finalized ZIP is produced and
// the claim endpoint refuses the artifact.
func TestAsyncArchiveDeletedItemFailsTask(t *testing.T) {
	env := newArchiveEnv(t, users.Permissions{Download: true})
	want := map[string]string{"a.txt": "aaa", "b.txt": "bbb", "c.txt": "ccc"}
	env.writeFiles("deldir", want)

	env.hook.Arm()
	view, _ := env.createTask(map[string]any{"path": "/deldir"}, env.token)
	env.hook.WaitEntered(t)

	// The manifest is fixed (Total=3); remove one of the not-yet-processed
	// items while the worker is parked before entry 0.
	victim := filepath.Join(env.scope, "deldir", "b.txt")
	if err := os.Remove(victim); err != nil {
		t.Fatal(err)
	}
	env.hook.Release()

	failed := env.waitForTerminal(view.ID, 10*time.Second)
	if failed.Status != archivetask.StatusFailed {
		t.Fatalf("status = %s, want failed", failed.Status)
	}
	if !strings.Contains(failed.Error, "b.txt") {
		t.Fatalf("failure error %q does not name the deleted entry b.txt", failed.Error)
	}
	if failed.Total != 3 {
		t.Fatalf("frozen total changed: %d", failed.Total)
	}

	// No downloadable result exists.
	rec := env.do(http.MethodGet, "/api/archives/"+view.ID+"/download", nil, env.token)
	if rec.Code != http.StatusConflict {
		t.Fatalf("download of failed task: status=%d body=%s (want 409)", rec.Code, rec.Body.String())
	}
	if _, err := os.Stat(env.mgr.ArtifactPath(view.ID)); !os.IsNotExist(err) {
		t.Fatalf("finalized artifact must not exist after failure, stat err=%v", err)
	}
	for _, name := range globArtifacts(t, env.dir) {
		t.Fatalf("artifact directory contains leftover file %q", filepath.Base(name))
	}

	// A path that does not exist at creation time is rejected up front.
	missing := env.do(http.MethodPost, "/api/archives",
		map[string]any{"path": "/no-such-directory"}, env.token)
	if missing.Code != http.StatusNotFound {
		t.Fatalf("create with missing root: status=%d body=%s (want 404)", missing.Code, missing.Body.String())
	}
	missingEntry := env.do(http.MethodPost, "/api/archives",
		map[string]any{"path": "/deldir", "files": []string{"ghost.txt"}}, env.token)
	if missingEntry.Code != http.StatusNotFound {
		t.Fatalf("create with missing explicit file: status=%d body=%s (want 404)", missingEntry.Code, missingEntry.Body.String())
	}
}

// Scenario 4: two identical create requests collapse onto one task; only one
// worker run and one artifact exist. The duplicate-after-success returns the
// same task/result.
func TestAsyncArchiveDuplicateTasksCollapse(t *testing.T) {
	env := newArchiveEnv(t, users.Permissions{Download: true})
	want := map[string]string{"a.txt": "1", "b.txt": "2", "c.txt": "3"}
	env.writeFiles("dupdir", want)

	env.hook.Arm()
	first, code1 := env.createTask(map[string]any{"path": "/dupdir"}, env.token)
	if code1 != http.StatusCreated {
		t.Fatalf("first create code=%d", code1)
	}
	env.hook.WaitEntered(t)

	second, code2 := env.createTask(map[string]any{"path": "/dupdir"}, env.token)
	if code2 != http.StatusOK {
		t.Fatalf("duplicate create should return 200 (dedup), got %d body via helper", code2)
	}
	if second.ID != first.ID {
		t.Fatalf("duplicate task id %s != original %s: two tasks were created", second.ID, first.ID)
	}
	if n := env.mgr.ActiveCount(); n != 1 {
		t.Fatalf("active runs = %d, want exactly 1", n)
	}

	env.hook.Release()
	done := env.waitForStatus(first.ID, archivetask.StatusSucceeded, 10*time.Second)
	assertZipFiles(t, env.do(http.MethodGet, "/api/archives/"+first.ID+"/download", nil, env.token).Body.Bytes(), want)

	// Repeating the request after completion still resolves to the same task
	// and the same single artifact.
	again, code3 := env.createTask(map[string]any{"path": "/dupdir"}, env.token)
	if code3 != http.StatusOK || again.ID != first.ID {
		t.Fatalf("post-success duplicate: code=%d id=%s (want 200/%s)", code3, again.ID, first.ID)
	}

	arts := globArtifacts(t, env.dir)
	if len(arts) != 1 || filepath.Base(arts[0]) != first.ID+".zip" {
		t.Fatalf("artifact dir = %v, want single %s.zip", arts, first.ID)
	}
	_ = done
}

// Cancel then retry reuses the same task ID and artifact slot; after retry
// the archive is valid and exactly one ZIP exists.
func TestAsyncArchiveCancelAndRetrySingleResult(t *testing.T) {
	env := newArchiveEnv(t, users.Permissions{Download: true})
	want := map[string]string{"a.txt": "aa", "b.txt": "bb", "c.txt": "cc"}
	env.writeFiles("crdir", want)

	env.hook.Arm()
	v, _ := env.createTask(map[string]any{"path": "/crdir"}, env.token)
	env.hook.WaitEntered(t)

	cancelRec := env.do(http.MethodPost, "/api/archives/"+v.ID+"/cancel", nil, env.token)
	if cancelRec.Code != http.StatusOK {
		t.Fatalf("cancel: %d %s", cancelRec.Code, cancelRec.Body.String())
	}
	canceled := decodeArchiveView(t, cancelRec)
	if canceled.Status != archivetask.StatusCanceled {
		t.Fatalf("cancel status = %s, want canceled", canceled.Status)
	}

	// The worker has wound down (Cancel waits on its done channel).
	deadline := time.Now().Add(2 * time.Second)
	for env.mgr.ActiveCount() != 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if n := env.mgr.ActiveCount(); n != 0 {
		t.Fatalf("active runs after cancel = %d, want 0", n)
	}
	if rec := env.do(http.MethodGet, "/api/archives/"+v.ID+"/download", nil, env.token); rec.Code != http.StatusConflict {
		t.Fatalf("download after cancel: code=%d want 409", rec.Code)
	}
	for _, name := range globArtifacts(t, env.dir) {
		t.Fatalf("leftover artifact after cancel: %q", filepath.Base(name))
	}

	// Cancel is idempotent.
	if rec := env.do(http.MethodPost, "/api/archives/"+v.ID+"/cancel", nil, env.token); rec.Code != 200 {
		t.Fatalf("idempotent cancel: %d", rec.Code)
	}

	// Retry the same task id; the hook is disarmed so the run completes.
	env.hook.Disarm()
	retryRec := env.do(http.MethodPost, "/api/archives/"+v.ID+"/retry", nil, env.token)
	if retryRec.Code != http.StatusOK {
		t.Fatalf("retry: %d %s", retryRec.Code, retryRec.Body.String())
	}
	retried := decodeArchiveView(t, retryRec)
	if retried.ID != v.ID {
		t.Fatalf("retry changed id %s -> %s", v.ID, retried.ID)
	}
	if retried.Attempt != 1 {
		t.Fatalf("attempt = %d, want 1", retried.Attempt)
	}
	done := env.waitForStatus(v.ID, archivetask.StatusSucceeded, 10*time.Second)
	if done.Attempt != 1 {
		t.Fatalf("final attempt = %d", done.Attempt)
	}
	rec := env.do(http.MethodGet, "/api/archives/"+v.ID+"/download", nil, env.token)
	if rec.Code != 200 {
		t.Fatalf("download after retry: %d %s", rec.Code, rec.Body.String())
	}
	assertZipFiles(t, rec.Body.Bytes(), want)

	arts := globArtifacts(t, env.dir)
	if len(arts) != 1 || filepath.Base(arts[0]) != v.ID+".zip" {
		t.Fatalf("artifact dir = %v, want exactly one %s.zip", arts, v.ID)
	}

	// Terminal success cannot be canceled/retried again.
	if rec := env.do(http.MethodPost, "/api/archives/"+v.ID+"/cancel", nil, env.token); rec.Code != http.StatusConflict {
		t.Fatalf("cancel succeeded task: code=%d want 409", rec.Code)
	}
	if rec := env.do(http.MethodPost, "/api/archives/"+v.ID+"/retry", nil, env.token); rec.Code != http.StatusConflict {
		t.Fatalf("retry succeeded task: code=%d want 409", rec.Code)
	}
}

// Losing the Download permission after a task succeeded must block claiming
// the old archive (the user record is reloaded per request).
func TestAsyncArchivePermissionRevocationBlocksClaim(t *testing.T) {
	env := newArchiveEnv(t, users.Permissions{Download: true})
	want := map[string]string{"secret.txt": "old-archive-content"}
	env.writeFiles("permdir", want)
	v, _ := env.createTask(map[string]any{"path": "/permdir"}, env.token)
	env.waitForStatus(v.ID, archivetask.StatusSucceeded, 10*time.Second)

	before := env.do(http.MethodGet, "/api/archives/"+v.ID+"/download", nil, env.token)
	if before.Code != 200 {
		t.Fatalf("pre-revocation claim: %d", before.Code)
	}

	// Swap the user store with one that reports Download=false for user 1.
	env.st.Users = &downloadRevokedStore{
		Store: env.st.Users,
		fs:    afero.NewBasePathFs(afero.NewOsFs(), env.scope),
	}

	after := env.do(http.MethodGet, "/api/archives/"+v.ID+"/download", nil, env.token)
	if after.Code != http.StatusForbidden {
		t.Fatalf("claim after permission loss: code=%d body=%s (want 403)", after.Code, after.Body.String())
	}
	if status := env.do(http.MethodGet, "/api/archives/"+v.ID, nil, env.token); status.Code != http.StatusForbidden {
		t.Fatalf("status after permission loss: code=%d (want 403)", status.Code)
	}
}

// Tasks are private: another authenticated user cannot read or claim them.
func TestAsyncArchiveOwnershipIsolation(t *testing.T) {
	env := newArchiveEnv(t, users.Permissions{Download: true})
	env.writeFiles("owndir", map[string]string{"a.txt": "owner"})
	v, _ := env.createTask(map[string]any{"path": "/owndir"}, env.token)
	env.waitForStatus(v.ID, archivetask.StatusSucceeded, 10*time.Second)

	if err := env.st.Users.Save(&users.User{Username: "u2", Password: "pw", Perm: users.Permissions{Download: true}}); err != nil {
		t.Fatal(err)
	}
	token2 := signTokenID(t, 2, users.Permissions{Download: true}, env.key)

	for _, target := range []string{
		"/api/archives/" + v.ID,
		"/api/archives/" + v.ID + "/download",
	} {
		rec := env.doWithToken(http.MethodGet, target, nil, token2)
		if rec.Code != http.StatusNotFound {
			t.Fatalf("user2 GET %s: code=%d body=%s (want 404)", target, rec.Code, rec.Body.String())
		}
	}
}

// A completed task survives a manager restart (same store + artifact dir) and
// remains the single claimable result.
func TestAsyncArchiveRestartKeepsCompletedResult(t *testing.T) {
	root := t.TempDir()
	scope := filepath.Join(root, "user")
	if err := os.MkdirAll(filepath.Join(scope, "restdir"), 0o755); err != nil {
		t.Fatal(err)
	}
	want := map[string]string{"a.txt": "r1", "b.txt": "r2", "c.txt": "r3"}
	for n, c := range want {
		if err := os.WriteFile(filepath.Join(scope, "restdir", n), []byte(c), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	key := []byte("test-signing-key")
	st := scopedUserStorage(t, scope, users.Permissions{Download: true}, key)
	token := signToken(t, users.Permissions{Download: true}, key)
	dir := filepath.Join(root, "arts")
	hook := newBlockingHook()

	newMgr := func() *archivetask.Manager {
		m, err := archivetask.NewManager(archivetask.Config{
			Store: st.ArchiveTasks, Dir: dir, TTL: time.Hour, SweepInterval: time.Hour,
			EntryHook: hook.Hook, LoadUser: archiveLoadUser(st),
		})
		if err != nil {
			t.Fatal(err)
		}
		return m
	}

	m1 := newMgr()
	h1 := handle(archiveTaskHandler(m1), "", st, &settings.Server{})
	rec := doArchiveRequest(t, h1, http.MethodPost, "/api/archives", token, map[string]any{"path": "/restdir"})
	if rec.Code != 201 {
		t.Fatalf("create: %d %s", rec.Code, rec.Body.String())
	}
	v := decodeArchiveView(t, rec)
	waitArchiveView(t, h1, token, v.ID, archivetask.StatusSucceeded)
	zipRec := doArchiveRequest(t, h1, http.MethodGet, "/api/archives/"+v.ID+"/download", token, nil)
	assertZipFiles(t, zipRec.Body.Bytes(), want)
	if err := m1.Close(); err != nil {
		t.Fatal(err)
	}

	// Simulate process restart: fresh manager over the same DB and dir.
	m2 := newMgr()
	t.Cleanup(func() { _ = m2.Close() })
	h2 := handle(archiveTaskHandler(m2), "", st, &settings.Server{})

	rec = doArchiveRequest(t, h2, http.MethodGet, "/api/archives/"+v.ID, token, nil)
	if rec.Code != 200 {
		t.Fatalf("status after restart: %d %s", rec.Code, rec.Body.String())
	}
	after := decodeArchiveView(t, rec)
	if after.Status != archivetask.StatusSucceeded {
		t.Fatalf("after restart status = %s, want succeeded", after.Status)
	}
	zipRec = doArchiveRequest(t, h2, http.MethodGet, "/api/archives/"+v.ID+"/download", token, nil)
	if zipRec.Code != 200 {
		t.Fatalf("claim after restart: %d %s", zipRec.Code, zipRec.Body.String())
	}
	assertZipFiles(t, zipRec.Body.Bytes(), want)

	arts := globArtifacts(t, dir)
	if len(arts) != 1 || filepath.Base(arts[0]) != v.ID+".zip" {
		t.Fatalf("after restart artifact dir = %v, want single %s.zip", arts, v.ID)
	}
}

// A task interrupted by a restart is reconciled to failed (no orphan
// downloadable artifact); retrying under the same ID produces exactly one ZIP.
func TestAsyncArchiveRestartInterruptedThenRetry(t *testing.T) {
	root := t.TempDir()
	scope := filepath.Join(root, "user")
	if err := os.MkdirAll(filepath.Join(scope, "intdir"), 0o755); err != nil {
		t.Fatal(err)
	}
	want := map[string]string{"a.txt": "i1", "b.txt": "i2", "c.txt": "i3"}
	for n, c := range want {
		if err := os.WriteFile(filepath.Join(scope, "intdir", n), []byte(c), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	key := []byte("test-signing-key")
	st := scopedUserStorage(t, scope, users.Permissions{Download: true}, key)
	token := signToken(t, users.Permissions{Download: true}, key)
	dir := filepath.Join(root, "arts")
	hook := newBlockingHook()

	newMgr := func() *archivetask.Manager {
		m, err := archivetask.NewManager(archivetask.Config{
			Store: st.ArchiveTasks, Dir: dir, TTL: time.Hour, SweepInterval: time.Hour,
			EntryHook: hook.Hook, LoadUser: archiveLoadUser(st),
		})
		if err != nil {
			t.Fatal(err)
		}
		return m
	}

	m1 := newMgr()
	h1 := handle(archiveTaskHandler(m1), "", st, &settings.Server{})
	hook.Arm()
	rec := doArchiveRequest(t, h1, http.MethodPost, "/api/archives", token, map[string]any{"path": "/intdir"})
	if rec.Code != 201 {
		t.Fatalf("create: %d %s", rec.Code, rec.Body.String())
	}
	v := decodeArchiveView(t, rec)
	hook.WaitEntered(t)

	// Process dies (graceful close cancels the worker); the temp artifact is
	// left on disk in a real crash but Close here unwinds cleanly.
	if err := m1.Close(); err != nil {
		t.Fatal(err)
	}

	// Restart recovery marks the interrupted task failed and clears slots.
	hook.Disarm()
	m2 := newMgr()
	t.Cleanup(func() { _ = m2.Close() })
	h2 := handle(archiveTaskHandler(m2), "", st, &settings.Server{})

	view := waitArchiveView(t, h2, token, v.ID, archivetask.StatusFailed)
	if !strings.Contains(view.Error, "重启") {
		t.Fatalf("recovery error = %q, want restart interruption note", view.Error)
	}
	if _, err := os.Stat(m2.ArtifactPath(v.ID)); !os.IsNotExist(err) {
		t.Fatalf("stale final artifact after recovery: %v", err)
	}
	if rec := doArchiveRequest(t, h2, http.MethodGet, "/api/archives/"+v.ID+"/download", token, nil); rec.Code != http.StatusConflict {
		t.Fatalf("download after recovery: %d want 409", rec.Code)
	}

	// Retry the same task id after restart.
	retry := doArchiveRequest(t, h2, http.MethodPost, "/api/archives/"+v.ID+"/retry", token, nil)
	if retry.Code != 200 {
		t.Fatalf("retry after restart: %d %s", retry.Code, retry.Body.String())
	}
	retried := decodeArchiveView(t, retry)
	if retried.ID != v.ID {
		t.Fatalf("retry id changed")
	}
	done := waitArchiveView(t, h2, token, v.ID, archivetask.StatusSucceeded)
	if done.Attempt != 1 {
		t.Fatalf("attempt = %d, want 1", done.Attempt)
	}
	zipRec := doArchiveRequest(t, h2, http.MethodGet, "/api/archives/"+v.ID+"/download", token, nil)
	if zipRec.Code != 200 {
		t.Fatalf("download retried archive: %d %s", zipRec.Code, zipRec.Body.String())
	}
	assertZipFiles(t, zipRec.Body.Bytes(), want)

	var zips, tmps []string
	entries, _ := os.ReadDir(dir)
	for _, en := range entries {
		if strings.HasSuffix(en.Name(), ".zip") {
			zips = append(zips, en.Name())
		}
		if strings.HasSuffix(en.Name(), ".tmp") {
			tmps = append(tmps, en.Name())
		}
	}
	if len(zips) != 1 || zips[0] != v.ID+".zip" {
		t.Fatalf("zip files = %v, want single %s.zip", zips, v.ID)
	}
	if len(tmps) != 0 {
		t.Fatalf("temp files left behind: %v", tmps)
	}
}

// Expired archives are reclaimed and the claim endpoint returns 410.
func TestAsyncArchiveTTLExpiry(t *testing.T) {
	env := newArchiveEnv(t, users.Permissions{Download: true}, func(c *archivetask.Config) {
		c.TTL = 20 * time.Millisecond
	})
	env.writeFiles("ttldir", map[string]string{"a.txt": "ttl"})
	v, _ := env.createTask(map[string]any{"path": "/ttldir"}, env.token)
	env.waitForStatus(v.ID, archivetask.StatusSucceeded, 10*time.Second)

	time.Sleep(80 * time.Millisecond)
	env.mgr.Sweep(context.Background())

	status := env.getTask(v.ID, env.token)
	if status.Status != archivetask.StatusExpired {
		t.Fatalf("after sweep status = %s, want expired", status.Status)
	}
	rec := env.do(http.MethodGet, "/api/archives/"+v.ID+"/download", nil, env.token)
	if rec.Code != http.StatusGone {
		t.Fatalf("claim expired: code=%d body=%s (want 410)", rec.Code, rec.Body.String())
	}
	if _, err := os.Stat(env.mgr.ArtifactPath(v.ID)); !os.IsNotExist(err) {
		t.Fatal("expired artifact file was not removed")
	}
}

// Users without the Download permission cannot use the archive API at all.
func TestAsyncArchiveRequiresDownloadPermission(t *testing.T) {
	env := newArchiveEnv(t, users.Permissions{})
	env.writeFiles("nodl", map[string]string{"a.txt": "x"})

	rec := env.do(http.MethodPost, "/api/archives", map[string]any{"path": "/nodl"}, env.token)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("create without download perm: %d (want 403)", rec.Code)
	}
	if rec := env.do(http.MethodGet, "/api/archives", nil, env.token); rec.Code != http.StatusForbidden {
		t.Fatalf("list without download perm: %d (want 403)", rec.Code)
	}
	if rec := env.do(http.MethodGet, "/api/archives/whatever/download", nil, env.token); rec.Code != http.StatusForbidden {
		t.Fatalf("download without download perm: %d (want 403)", rec.Code)
	}
}

// DELETE removes a finished task record and its artifact; afterwards the id
// is gone and the ZIP is no longer claimable.
func TestAsyncArchiveDeleteRemovesTaskAndArtifact(t *testing.T) {
	env := newArchiveEnv(t, users.Permissions{Download: true})
	env.writeFiles("delme", map[string]string{"a.txt": "delete-me"})
	v, _ := env.createTask(map[string]any{"path": "/delme"}, env.token)
	env.waitForStatus(v.ID, archivetask.StatusSucceeded, 10*time.Second)
	if _, err := os.Stat(env.mgr.ArtifactPath(v.ID)); err != nil {
		t.Fatalf("artifact before delete: %v", err)
	}

	rec := env.do(http.MethodDelete, "/api/archives/"+v.ID, nil, env.token)
	if rec.Code != http.StatusOK {
		t.Fatalf("DELETE task: %d %s", rec.Code, rec.Body.String())
	}
	if rec := env.do(http.MethodGet, "/api/archives/"+v.ID, nil, env.token); rec.Code != http.StatusNotFound {
		t.Fatalf("GET after delete: code=%d want 404", rec.Code)
	}
	if rec := env.do(http.MethodGet, "/api/archives/"+v.ID+"/download", nil, env.token); rec.Code != http.StatusNotFound {
		t.Fatalf("download after delete: code=%d want 404", rec.Code)
	}
	if _, err := os.Stat(env.mgr.ArtifactPath(v.ID)); !os.IsNotExist(err) {
		t.Fatalf("artifact still present after DELETE: %v", err)
	}
}

// Query-string and raw-URL create styles work for curl-style clients.
func TestAsyncArchiveQueryAndURLStyles(t *testing.T) {
	env := newArchiveEnv(t, users.Permissions{Download: true})
	env.writeFiles("qdir", map[string]string{"x.txt": "x", "y.txt": "yy"})

	// Resource path in the URL suffix, algo in query.
	rec := env.do(http.MethodPost, "/api/archives/qdir?algo=zip", nil, env.token)
	if rec.Code != http.StatusCreated {
		t.Fatalf("URL-style create: %d %s", rec.Code, rec.Body.String())
	}
	v := decodeArchiveView(t, rec)
	env.waitForStatus(v.ID, archivetask.StatusSucceeded, 10*time.Second)
	assertZipFiles(t, env.do(http.MethodGet, "/api/archives/"+v.ID+"/download", nil, env.token).Body.Bytes(),
		map[string]string{"x.txt": "x", "y.txt": "yy"})

	// path + comma-separated files in the query string. The manifest is
	// identical to the URL-style request above, so dedup may collapse it.
	rec2 := env.do(http.MethodPost, "/api/archives?path=/qdir&files=x.txt,y.txt", nil, env.token)
	if rec2.Code != http.StatusCreated && rec2.Code != http.StatusOK {
		t.Fatalf("query-style create: %d %s", rec2.Code, rec2.Body.String())
	}
	v2 := decodeArchiveView(t, rec2)
	env.waitForStatus(v2.ID, archivetask.StatusSucceeded, 10*time.Second)
	assertZipFiles(t, env.do(http.MethodGet, "/api/archives/"+v2.ID+"/download", nil, env.token).Body.Bytes(),
		map[string]string{"x.txt": "x", "y.txt": "yy"})
}

// The full NewHandler router wires the archive routes and the injected
// manager end-to-end (including auth middleware and JSON routing).
func TestAsyncArchiveWiredIntoNewHandler(t *testing.T) {
	root := t.TempDir()
	scope := filepath.Join(root, "user")
	if err := os.MkdirAll(filepath.Join(scope, "wired"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(scope, "wired", "a.txt"), []byte("wired"), 0o644); err != nil {
		t.Fatal(err)
	}
	key := []byte("test-signing-key")
	st := scopedUserStorage(t, scope, users.Permissions{Download: true}, key)
	token := signToken(t, users.Permissions{Download: true}, key)

	mgr, err := archivetask.NewManager(archivetask.Config{
		Store: st.ArchiveTasks, Dir: filepath.Join(root, "arts"), TTL: time.Hour,
		SweepInterval: time.Hour, LoadUser: archiveLoadUser(st),
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = mgr.Close() })

	uploadCache, err := NewUploadCache("")
	if err != nil {
		t.Fatal(err)
	}
	handler, err := NewHandler(
		img.New(1), diskcache.NewNoOp(), uploadCache, st,
		&settings.Server{}, fstest.MapFS{}, WithArchiveManager(mgr),
	)
	if err != nil {
		t.Fatalf("NewHandler: %v", err)
	}

	rec := doArchiveRequest(t, handler, http.MethodPost, "/api/archives", token,
		map[string]any{"path": "/wired"})
	if rec.Code != http.StatusCreated {
		t.Fatalf("wired create: %d %s", rec.Code, rec.Body.String())
	}
	v := decodeArchiveView(t, rec)
	waitArchiveView(t, handler, token, v.ID, archivetask.StatusSucceeded)
	dl := doArchiveRequest(t, handler, http.MethodGet, "/api/archives/"+v.ID+"/download", token, nil)
	if dl.Code != http.StatusOK {
		t.Fatalf("wired download: %d %s", dl.Code, dl.Body.String())
	}
	assertZipFiles(t, dl.Body.Bytes(), map[string]string{"a.txt": "wired"})

	// Unknown archive action -> 404 from the router/dispatch.
	nf := doArchiveRequest(t, handler, http.MethodGet, "/api/archives/"+v.ID+"/bogus", token, nil)
	if nf.Code != http.StatusNotFound {
		t.Fatalf("unknown action: %d want 404", nf.Code)
	}
}

// --- small shared helpers for the standalone (non-env) tests ---

func (e *archiveEnv) doWithToken(method, target string, body any, token string) *httptest.ResponseRecorder {
	return e.do(method, target, body, token)
}

func doArchiveRequest(t *testing.T, h http.Handler, method, target, token string, body any) *httptest.ResponseRecorder {
	t.Helper()
	var rdr io.Reader = http.NoBody
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		rdr = bytes.NewReader(b)
	}
	req := httptest.NewRequest(method, target, rdr)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if token != "" {
		req.Header.Set("X-Auth", token)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func waitArchiveView(t *testing.T, h http.Handler, token, id string, want archivetask.Status) archiveTaskView {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	var last archiveTaskView
	for time.Now().Before(deadline) {
		rec := doArchiveRequest(t, h, http.MethodGet, "/api/archives/"+id, token, nil)
		if rec.Code != http.StatusOK {
			t.Fatalf("poll %s: %d %s", id, rec.Code, rec.Body.String())
		}
		last = decodeArchiveView(t, rec)
		if last.Status == want {
			return last
		}
		if last.Status == archivetask.StatusFailed || last.Status == archivetask.StatusCanceled {
			t.Fatalf("task %s terminal %s: %s", id, last.Status, last.Error)
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("timeout waiting %s; last=%q err=%q", want, last.Status, last.Error)
	return last
}

func signTokenID(t *testing.T, id uint, perm users.Permissions, key []byte) string {
	t.Helper()
	claims := &authToken{
		User: userInfo{ID: id, Username: fmt.Sprintf("u%d", id), Perm: perm},
		RegisteredClaims: jwt.RegisteredClaims{
			IssuedAt:  jwt.NewNumericDate(time.Now().Add(-time.Minute)),
			ExpiresAt: jwt.NewNumericDate(time.Now().Add(time.Hour)),
		},
	}
	signed, err := jwt.NewWithClaims(jwt.SigningMethodHS256, claims).SignedString(key)
	if err != nil {
		t.Fatalf("sign token: %v", err)
	}
	return signed
}

// downloadRevokedStore wraps a users.Store and forces Download=false while
// injecting a fresh scoped filesystem rooted at scope.
type downloadRevokedStore struct {
	users.Store
	fs afero.Fs
}

func (s *downloadRevokedStore) Get(baseScope string, followExternalSymlinks bool, id interface{}) (*users.User, error) {
	u, err := s.Store.Get(baseScope, followExternalSymlinks, id)
	if err != nil {
		return nil, err
	}
	u.Fs = files.NewScopedFs(s.fs, "/")
	u.Perm.Download = false
	return u, nil
}
