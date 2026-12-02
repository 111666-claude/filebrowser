package fbhttp

// Controlled concurrency regression tests for the TUS same-offset race:
// two clients PATCHing the same final chunk at the same Upload-Offset must
// result in exactly one successful transition, one recoverable 409 carrying
// the real current offset, a file of exactly Upload-Length with the exact
// bytes, and exactly one completion hook. Different uploads stay parallel,
// and an interrupted/failed chunk leaves a disk-derived offset that can be
// queried with HEAD and resumed.

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/asdine/storm/v3"
	"github.com/spf13/afero"

	"github.com/filebrowser/filebrowser/v2/settings"
	"github.com/filebrowser/filebrowser/v2/storage/bolt"
	"github.com/filebrowser/filebrowser/v2/users"
)

// ---------------------------------------------------------------------------
// Controllable filesystem gates
// ---------------------------------------------------------------------------

// uid402WriteGateFs wraps an afero filesystem and parks every Write to a
// gated basename inside the Write call until release is closed. entered is
// signalled (buffered) each time a gated writer parks. This lets a test put
// concurrent PATCH handlers at a known point instead of relying on timing.
type uid402WriteGateFs struct {
	afero.Fs

	mu      sync.Mutex
	armed   bool
	names   map[string]struct{}
	entered chan struct{}
	release chan struct{}
}

func newUID402WriteGate(names ...string) *uid402WriteGateFs {
	m := make(map[string]struct{}, len(names))
	for _, n := range names {
		m[n] = struct{}{}
	}
	return &uid402WriteGateFs{
		Fs:      afero.NewOsFs(),
		names:   m,
		entered: make(chan struct{}, 32),
		release: make(chan struct{}),
	}
}

func (g *uid402WriteGateFs) Arm() {
	g.mu.Lock()
	g.armed = true
	g.mu.Unlock()
}

func (g *uid402WriteGateFs) Release() { close(g.release) }

// WaitEntered waits until n gated writers have parked.
func (g *uid402WriteGateFs) WaitEntered(t *testing.T, n int) {
	t.Helper()
	for i := 0; i < n; i++ {
		select {
		case <-g.entered:
		case <-time.After(10 * time.Second):
			t.Fatalf("write gate: timed out waiting for parked writer %d/%d", i+1, n)
		}
	}
}

func (g *uid402WriteGateFs) OpenFile(name string, flag int, perm os.FileMode) (afero.File, error) {
	f, err := g.Fs.OpenFile(name, flag, perm)
	if err != nil {
		return nil, err
	}
	return &uid402WriteGateFile{File: f, gate: g, name: name}, nil
}

type uid402WriteGateFile struct {
	afero.File
	gate *uid402WriteGateFs
	name string
}

func (f *uid402WriteGateFile) Write(p []byte) (int, error) {
	g := f.gate
	g.mu.Lock()
	_, gated := g.names[filepath.Base(f.name)]
	armed := g.armed
	g.mu.Unlock()
	if armed && gated {
		select {
		case g.entered <- struct{}{}:
		default:
		}
		<-g.release
	}
	return f.File.Write(p)
}

// uid402FailFirstWriteFs makes the first Write to a named file persist its
// bytes and then return an error, simulating a mid-chunk storage failure.
type uid402FailFirstWriteFs struct {
	afero.Fs
	target   string
	failNext atomic.Bool
}

func newUID402FailFirstWrite(target string) *uid402FailFirstWriteFs {
	g := &uid402FailFirstWriteFs{Fs: afero.NewOsFs(), target: target}
	g.failNext.Store(true)
	return g
}

func (g *uid402FailFirstWriteFs) OpenFile(name string, flag int, perm os.FileMode) (afero.File, error) {
	f, err := g.Fs.OpenFile(name, flag, perm)
	if err != nil {
		return nil, err
	}
	return &uid402FailWriteFile{File: f, fs: g, name: name}, nil
}

type uid402FailWriteFile struct {
	afero.File
	fs   *uid402FailFirstWriteFs
	name string
}

var errUID402SimulatedWrite = errors.New("uid402 simulated write failure")

func (f *uid402FailWriteFile) Write(p []byte) (int, error) {
	if filepath.Base(f.name) == f.fs.target && f.fs.failNext.CompareAndSwap(true, false) {
		// Persist what was handed to the write before reporting the failure,
		// so the on-disk offset reflects a partially written chunk.
		n, _ := f.File.Write(p)
		return n, errUID402SimulatedWrite
	}
	return f.File.Write(p)
}

// ---------------------------------------------------------------------------
// Fixture
// ---------------------------------------------------------------------------

type uid402TusEnv struct {
	t       *testing.T
	root    string
	scope   string
	srv     *httptest.Server
	client  *http.Client
	token   string
	cache   *memoryUploadCache
	hookLog string
}

func newUID402TusEnv(t *testing.T, inner afero.Fs) *uid402TusEnv {
	t.Helper()

	root := t.TempDir()
	scope := filepath.Join(root, "user")
	if err := os.MkdirAll(scope, 0o755); err != nil {
		t.Fatal(err)
	}
	hookLog := filepath.Join(root, "hooks.log")

	key := []byte("test-signing-key")
	perm := users.Permissions{Create: true, Modify: true}

	db, err := storm.Open(filepath.Join(t.TempDir(), "db"))
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })

	st, err := bolt.NewStorage(db)
	if err != nil {
		t.Fatalf("new storage: %v", err)
	}
	if err := st.Users.Save(&users.User{Username: "u", Password: "pw", Perm: perm}); err != nil {
		t.Fatal(err)
	}
	// Count completion hooks with a real blocking after_upload command that
	// appends one marker line per invocation. Shell is set so the redirection
	// is interpreted by /bin/sh exactly as in a production hook config.
	hookCmd := fmt.Sprintf("printf 'HOOK\\n' >> %q", hookLog)
	if err := st.Settings.Save(&settings.Settings{
		Key:   key,
		Shell: []string{"/bin/sh", "-c"},
		Commands: map[string][]string{
			"after_upload": {hookCmd},
		},
	}); err != nil {
		t.Fatal(err)
	}
	st.Users = &customFSUser{
		Store: st.Users,
		fs:    afero.NewBasePathFs(inner, scope),
	}

	cache := newMemoryUploadCache()
	t.Cleanup(cache.Close)

	serverSettings := &settings.Server{EnableExec: true}
	post := handle(tusPostHandler(cache), "/api/tus", st, serverSettings)
	head := handle(tusHeadHandler(cache), "/api/tus", st, serverSettings)
	patch := handle(tusPatchHandler(cache), "/api/tus", st, serverSettings)

	mux := http.NewServeMux()
	mux.HandleFunc("/api/tus/", func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodPost:
			post.ServeHTTP(w, r)
		case http.MethodHead:
			head.ServeHTTP(w, r)
		case http.MethodPatch:
			patch.ServeHTTP(w, r)
		default:
			w.WriteHeader(http.StatusMethodNotAllowed)
		}
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	return &uid402TusEnv{
		t:       t,
		root:    root,
		scope:   scope,
		srv:     srv,
		client:  srv.Client(),
		token:   signToken(t, perm, key),
		cache:   cache,
		hookLog: hookLog,
	}
}

// createUpload creates a TUS upload and returns its absolute PATCH/HEAD URL.
func (e *uid402TusEnv) createUpload(name string, length int) string {
	e.t.Helper()
	req, err := http.NewRequest(http.MethodPost, e.srv.URL+"/api/tus/"+name+"?override=false", http.NoBody)
	if err != nil {
		e.t.Fatal(err)
	}
	req.Header.Set("X-Auth", e.token)
	req.Header.Set("Upload-Length", fmt.Sprintf("%d", length))

	res, err := e.client.Do(req)
	if err != nil {
		e.t.Fatalf("POST create %s: %v", name, err)
	}
	body, _ := io.ReadAll(res.Body)
	res.Body.Close()
	if res.StatusCode != http.StatusCreated {
		e.t.Fatalf("POST create %s: status %d body %q", name, res.StatusCode, body)
	}
	location := res.Header.Get("Location")
	if location == "" {
		e.t.Fatalf("POST create %s: missing Location", name)
	}
	return e.srv.URL + location
}

type uid402PatchResult struct {
	status int
	offset string
	err    error
}

// patch sends one PATCH with the given offset and body. The response body is
// drained and closed so connections stay reusable.
func (e *uid402TusEnv) patch(url string, offset int64, body []byte) uid402PatchResult {
	e.t.Helper()
	req, err := http.NewRequest(http.MethodPatch, url, bytes.NewReader(body))
	if err != nil {
		return uid402PatchResult{err: err}
	}
	req.Header.Set("X-Auth", e.token)
	req.Header.Set("Content-Type", "application/offset+octet-stream")
	req.Header.Set("Upload-Offset", fmt.Sprintf("%d", offset))

	res, err := e.client.Do(req)
	if err != nil {
		return uid402PatchResult{err: err}
	}
	defer res.Body.Close()
	_, _ = io.Copy(io.Discard, res.Body)
	return uid402PatchResult{status: res.StatusCode, offset: res.Header.Get("Upload-Offset")}
}

func (e *uid402TusEnv) headOffset(url string) (int, string, string) {
	e.t.Helper()
	req, err := http.NewRequest(http.MethodHead, url, http.NoBody)
	if err != nil {
		e.t.Fatal(err)
	}
	req.Header.Set("X-Auth", e.token)
	res, err := e.client.Do(req)
	if err != nil {
		e.t.Fatalf("HEAD %s: %v", url, err)
	}
	defer res.Body.Close()
	_, _ = io.Copy(io.Discard, res.Body)
	return res.StatusCode, res.Header.Get("Upload-Offset"), res.Header.Get("Upload-Length")
}

func (e *uid402TusEnv) hookMarkers() int {
	b, err := os.ReadFile(e.hookLog)
	if err != nil {
		return 0
	}
	return bytes.Count(b, []byte("HOOK\n"))
}

func (e *uid402TusEnv) waitHookMarkers(want int) {
	e.t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if got := e.hookMarkers(); got >= want {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	e.t.Fatalf("after_upload hook markers = %d, want %d", e.hookMarkers(), want)
}

func uid402Payload(size int) []byte {
	p := make([]byte, size)
	for i := range p {
		p[i] = byte(i%251 + 1)
	}
	return p
}

func (e *uid402TusEnv) readFile(name string) []byte {
	e.t.Helper()
	b, err := os.ReadFile(filepath.Join(e.scope, name))
	if err != nil {
		e.t.Fatalf("read %s: %v", name, err)
	}
	return b
}

// waitQueuedBlocks waits until n goroutines are blocked on the registry locks.
func (e *uid402TusEnv) waitQueuedBlocks(n int) {
	e.t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if e.cache.locks.waitingTotal() >= n {
			return
		}
		time.Sleep(time.Millisecond)
	}
	e.t.Fatalf("timed out waiting for %d queued lock waiters (got %d)", n, e.cache.locks.waitingTotal())
}

// ---------------------------------------------------------------------------
// Tests
// ---------------------------------------------------------------------------

// The core regression: N clients send the identical final chunk at the same
// Upload-Offset simultaneously. The offset check, write and completion are one
// locked transition per upload: exactly one request wins (204, offset ==
// length), every other request gets a recoverable 409 whose Upload-Offset is
// the committed final offset. The file must be exactly the declared length
// with the exact bytes, and the completion hook must run exactly once.
func TestUID402ConcurrentSameOffsetFinalChunkSingleWinner(t *testing.T) {
	const (
		nClients = 4
		fileName = "race.bin"
		length   = 4096
		prefix   = 2048
	)

	gate := newUID402WriteGate(fileName)
	e := newUID402TusEnv(t, gate)
	payload := uid402Payload(length)
	uploadURL := e.createUpload(fileName, length)

	// Land the prefix so the on-disk offset is `prefix` and only the final
	// chunk remains. This PATCH runs while the gate is disarmed.
	if r := e.patch(uploadURL, 0, payload[:prefix]); r.status != http.StatusNoContent {
		t.Fatalf("prefix PATCH: %+v", r)
	}

	gate.Arm()

	start := make(chan struct{})
	var wg sync.WaitGroup
	results := make(chan uid402PatchResult, nClients)
	for i := 0; i < nClients; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			results <- e.patch(uploadURL, prefix, payload[prefix:length])
		}()
	}
	close(start)

	// One writer wins the lock and parks inside the gated write.
	gate.WaitEntered(t, 1)
	// The remaining clients must be queued on the same per-upload lock before
	// the winner is allowed to commit, making the interleaving deterministic.
	e.waitQueuedBlocks(nClients - 1)
	// Give any client still in its pre-lock stat/GetLength phase a moment to
	// reach the queue; the waiter count assertion above already proves the
	// queue, this only smooths scheduling for the release.
	time.Sleep(20 * time.Millisecond)

	gate.Release()
	wg.Wait()
	close(results)

	var wins, conflicts int
	for r := range results {
		if r.err != nil {
			t.Fatalf("concurrent PATCH transport error: %v", r.err)
		}
		t.Logf("concurrent PATCH: status=%d Upload-Offset=%q", r.status, r.offset)
		switch r.status {
		case http.StatusNoContent:
			wins++
			if r.offset != fmt.Sprintf("%d", length) {
				t.Errorf("winning PATCH Upload-Offset = %q, want %d", r.offset, length)
			}
		case http.StatusConflict:
			conflicts++
			// Recoverable: the conflict tells the client the real committed
			// offset, which equals the declared length for this final chunk.
			if r.offset != fmt.Sprintf("%d", length) {
				t.Errorf("losing PATCH 409 Upload-Offset = %q, want %d", r.offset, length)
			}
		default:
			t.Errorf("unexpected concurrent PATCH status %d (offset %q)", r.status, r.offset)
		}
	}

	if wins != 1 {
		t.Errorf("successful PATCH count = %d, want exactly 1", wins)
	}
	if conflicts != nClients-1 {
		t.Errorf("conflict PATCH count = %d, want %d", conflicts, nClients-1)
	}

	got := e.readFile(fileName)
	if len(got) != length {
		t.Fatalf("final file length = %d, want %d (double append overshoot)", len(got), length)
	}
	if !bytes.Equal(got, payload) {
		t.Fatal("final file bytes do not match the uploaded payload")
	}

	e.waitHookMarkers(1)
	if markers := e.hookMarkers(); markers != 1 {
		t.Errorf("after_upload hook fired %d times, want exactly 1", markers)
	}
}

// Locks are per upload key: two different uploads must be able to run their
// write transitions at the same time (both park inside the write gate
// together), and each completes with its own single hook invocation.
func TestUID402DifferentUploadsRunInParallel(t *testing.T) {
	const length = 2048
	gate := newUID402WriteGate("a.bin", "b.bin")
	e := newUID402TusEnv(t, gate)

	payloadA := uid402Payload(length)
	payloadB := bytes.Repeat([]byte("B"), length)
	urlA := e.createUpload("a.bin", length)
	urlB := e.createUpload("b.bin", length)

	gate.Arm()
	start := make(chan struct{})
	var wg sync.WaitGroup
	resA := make(chan uid402PatchResult, 1)
	resB := make(chan uid402PatchResult, 1)
	wg.Add(2)
	go func() { defer wg.Done(); <-start; resA <- e.patch(urlA, 0, payloadA) }()
	go func() { defer wg.Done(); <-start; resB <- e.patch(urlB, 0, payloadB) }()
	close(start)

	// Both writers must be parked simultaneously: a global lock (or a
	// per-process throttle that serializes everything) would leave only one
	// parked and this wait would time out.
	gate.WaitEntered(t, 2)
	gate.Release()
	wg.Wait()

	ra := <-resA
	rb := <-resB
	if ra.err != nil || ra.status != http.StatusNoContent || ra.offset != fmt.Sprintf("%d", length) {
		t.Fatalf("upload A result: %+v", ra)
	}
	if rb.err != nil || rb.status != http.StatusNoContent || rb.offset != fmt.Sprintf("%d", length) {
		t.Fatalf("upload B result: %+v", rb)
	}
	if got := e.readFile("a.bin"); !bytes.Equal(got, payloadA) || len(got) != length {
		t.Errorf("a.bin mismatch: len=%d equal=%v", len(got), bytes.Equal(got, payloadA))
	}
	if got := e.readFile("b.bin"); !bytes.Equal(got, payloadB) || len(got) != length {
		t.Errorf("b.bin mismatch: len=%d equal=%v", len(got), bytes.Equal(got, payloadB))
	}

	e.waitHookMarkers(2)
	if markers := e.hookMarkers(); markers != 2 {
		t.Errorf("after_upload hook markers = %d, want 2 (one per upload)", markers)
	}
}

// A chunk that fails mid-write leaves the bytes already persisted on disk;
// HEAD must report that durable offset and the client must be able to resume
// from it with the remaining bytes, completing the file byte-for-byte with a
// single hook run. The cache/lock state never masks the disk offset.
func TestUID402ResumeAfterFailedChunkUsesDiskOffset(t *testing.T) {
	const (
		fileName = "broken.bin"
		length   = 4096
		first    = 2048
	)

	inner := newUID402FailFirstWrite(fileName)
	e := newUID402TusEnv(t, inner)
	payload := uid402Payload(length)
	url := e.createUpload(fileName, length)

	// The first final-ish chunk writes its bytes and then fails.
	r := e.patch(url, 0, payload[:first])
	if r.err != nil {
		t.Fatalf("failed-chunk PATCH transport error: %v", r.err)
	}
	if r.status != http.StatusInternalServerError {
		t.Fatalf("failing write PATCH: status %d, want 500", r.status)
	}

	// The partial chunk is durable and the offset is queryable.
	if got := e.readFile(fileName); len(got) != first || !bytes.Equal(got, payload[:first]) {
		t.Fatalf("partial file after failed write: len=%d equal=%v", len(got), bytes.Equal(got, payload[:first]))
	}
	status, off, total := e.headOffset(url)
	if status != http.StatusOK {
		t.Fatalf("HEAD after failure: status %d", status)
	}
	if off != fmt.Sprintf("%d", first) {
		t.Errorf("HEAD Upload-Offset = %q, want %d", off, first)
	}
	if total != fmt.Sprintf("%d", length) {
		t.Errorf("HEAD Upload-Length = %q, want %d", total, length)
	}

	// Resume exactly from the reported disk offset with the remaining bytes.
	r = e.patch(url, first, payload[first:length])
	if r.err != nil {
		t.Fatalf("resume PATCH transport error: %v", r.err)
	}
	if r.status != http.StatusNoContent || r.offset != fmt.Sprintf("%d", length) {
		t.Fatalf("resume PATCH: %+v", r)
	}

	got := e.readFile(fileName)
	if len(got) != length || !bytes.Equal(got, payload) {
		t.Fatalf("resumed file mismatch: len=%d equal=%v", len(got), bytes.Equal(got, payload))
	}

	e.waitHookMarkers(1)
	if markers := e.hookMarkers(); markers != 1 {
		t.Errorf("after_upload hook markers = %d, want exactly 1 after resume", markers)
	}
}

// Unit-level guarantees for the per-key registry: same key mutual exclusion
// and queuing visibility, different keys independent, and map entries are
// reclaimed after release.
func TestUID402UploadLockRegistrySemantics(t *testing.T) {
	r := newUploadLockRegistry()

	// Different keys are both immediately available.
	releaseA := r.Lock("upload-a")
	releaseB := r.Lock("upload-b")
	releaseB()
	releaseA()

	// Same key: a second caller blocks until the holder releases.
	release := r.Lock("same")
	acquired := make(chan struct{})
	go func() {
		rel := r.Lock("same")
		close(acquired)
		rel()
	}()

	deadline := time.Now().Add(2 * time.Second)
	for r.waitingForKey("same") != 1 {
		if time.Now().After(deadline) {
			t.Fatalf("second lock did not queue (waiting=%d)", r.waitingForKey("same"))
		}
		time.Sleep(time.Millisecond)
	}

	select {
	case <-acquired:
		t.Fatal("second caller acquired the same lock while it was held")
	default:
	}

	release()
	select {
	case <-acquired:
	case <-time.After(2 * time.Second):
		t.Fatal("queued caller was not released after unlock")
	}

	// All hand-outs released: the refcounted map entry must be gone.
	deadline = time.Now().Add(2 * time.Second)
	for {
		r.mu.Lock()
		_, exists := r.locks["same"]
		r.mu.Unlock()
		if !exists {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("lock registry retained the key after all releases")
		}
		time.Sleep(time.Millisecond)
	}
}
