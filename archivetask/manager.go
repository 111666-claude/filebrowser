package archivetask

import (
	"archive/zip"
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"
)

// EntryHook is an optional synchronization callback invoked before each
// manifest entry is written. It is primarily used by deterministic tests;
// production leaves it nil. Returning an error aborts the task.
type EntryHook func(ctx context.Context, task *Task, index int, entry Entry) error

// Config configures a Manager.
type Config struct {
	// Store persists task records (required).
	Store Store
	// Dir is the private directory holding finalized <id>.zip artifacts and
	// temporary .<id>.tmp files (required; created with 0700).
	Dir string
	// LoadUser loads the current user (with its scoped filesystem) when a
	// worker starts. This is what makes permission revocation and user
	// deletion take effect for background runs.
	LoadUser func(userID uint) (*FsUser, error)

	// TTL is how long a succeeded archive stays claimable. Defaults to
	// DefaultTTL.
	TTL time.Duration
	// SweepInterval controls the expired-artifact reaper. Defaults to
	// DefaultSweepInterval.
	SweepInterval time.Duration
	// Concurrency bounds simultaneous builds. Defaults to DefaultConcurrency.
	Concurrency int
	// Now is injectable for tests.
	Now func() time.Time
	// EntryHook is optional test instrumentation.
	EntryHook EntryHook
}

// runState tracks a live (queued/running) goroutine for one task ID.
type runState struct {
	task   *Task
	cancel context.CancelFunc
	done   chan struct{}

	mu       sync.Mutex
	snapshot *Task
}

// Manager owns the archive task store, artifact directory and worker pool.
// A Manager is safe for concurrent use by HTTP handlers.
type Manager struct {
	cfg Config
	sem chan struct{}

	runs sync.Map // task ID -> *runState

	// taskLocks serializes terminal-state transitions for one task id
	// (Cancel vs. the worker's success/failure commit).
	taskLocks sync.Map // task ID -> *sync.Mutex
	// keyLocks serializes creation for one dedup key so two concurrent
	// identical POSTs cannot both insert a task.
	keyLocks sync.Map // dedup key -> *sync.Mutex

	rootCtx    context.Context
	cancelRoot context.CancelFunc
	wg         sync.WaitGroup
	closed     atomic.Bool
}

func (m *Manager) taskLock(id string) *sync.Mutex {
	v, _ := m.taskLocks.LoadOrStore(id, &sync.Mutex{})
	return v.(*sync.Mutex)
}

func (m *Manager) keyLock(key string) *sync.Mutex {
	v, _ := m.keyLocks.LoadOrStore(key, &sync.Mutex{})
	return v.(*sync.Mutex)
}

// NewManager creates a Manager, reconciles persisted state after a restart
// and starts the expiry sweeper.
func NewManager(cfg Config) (*Manager, error) {
	if cfg.Store == nil {
		return nil, errors.New("archivetask: Store is required")
	}
	if cfg.Dir == "" {
		return nil, errors.New("archivetask: artifact Dir is required")
	}
	if cfg.LoadUser == nil {
		return nil, errors.New("archivetask: LoadUser is required")
	}
	if cfg.TTL <= 0 {
		cfg.TTL = DefaultTTL
	}
	if cfg.SweepInterval <= 0 {
		cfg.SweepInterval = DefaultSweepInterval
	}
	if cfg.Concurrency <= 0 {
		cfg.Concurrency = DefaultConcurrency
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if err := os.MkdirAll(cfg.Dir, 0o700); err != nil {
		return nil, fmt.Errorf("create archive directory %q: %w", cfg.Dir, err)
	}

	m := &Manager{
		cfg: cfg,
		sem: make(chan struct{}, cfg.Concurrency),
	}
	m.rootCtx, m.cancelRoot = context.WithCancel(context.Background())

	m.recoverFromRestart()

	m.wg.Add(1)
	go m.sweepLoop()

	return m, nil
}

// ArtifactPath returns the single finalized artifact path for a task. The
// path is derived from the task ID, so retry and restart always converge on
// the same downloadable result slot.
func (m *Manager) ArtifactPath(id string) string {
	return filepath.Join(m.cfg.Dir, id+".zip")
}

func (m *Manager) tempPath(id string) string {
	return filepath.Join(m.cfg.Dir, "."+id+".tmp")
}

func (m *Manager) removeArtifactFiles(id string) {
	_ = os.Remove(m.ArtifactPath(id))
	_ = os.Remove(m.tempPath(id))
}

// ActiveCount reports how many tasks currently have a live run state.
// Test/debug helper.
func (m *Manager) ActiveCount() int {
	n := 0
	m.runs.Range(func(_, _ any) bool { n++; return true })
	return n
}

// Create freezes spec.Entries into a new task and enqueues it. Identical
// requests from the same user collapse onto the existing live/recent task
// (deduplicated is true in that case), guaranteeing duplicate submissions do
// not create two downloadable results.
func (m *Manager) Create(spec Spec) (*Task, bool, error) {
	if spec.UserID == 0 {
		return nil, false, errors.New("archivetask: user id is required")
	}
	if spec.Algo == "" {
		spec.Algo = "zip"
	}
	if spec.Algo != "zip" {
		return nil, false, fmt.Errorf("archivetask: unsupported algo %q", spec.Algo)
	}
	// An empty manifest (e.g. an empty directory) is allowed: the worker
	// publishes a valid empty ZIP, matching the synchronous download behavior.

	key := DedupKey(spec.UserID, spec.Algo, spec.Entries)

	// Serialize concurrent identical creates within this process so a
	// double-click / parallel retries cannot insert two tasks.
	keyMu := m.keyLock(key)
	keyMu.Lock()
	defer keyMu.Unlock()

	if existing, err := m.cfg.Store.FindDedupTask(spec.UserID, key); err == nil {
		if m.isReusable(existing) {
			view, viewErr := m.View(existing.ID)
			return view, true, viewErr
		}
	} else if !errors.Is(err, ErrNotFound) {
		return nil, false, err
	}

	id, err := NewID()
	if err != nil {
		return nil, false, err
	}
	now := m.cfg.Now()
	t := &Task{
		ID:        id,
		UserID:    spec.UserID,
		DedupKey:  key,
		Name:      spec.Name,
		Algo:      spec.Algo,
		Status:    StatusQueued,
		Entries:   spec.Entries,
		Total:     len(spec.Entries),
		CreatedAt: now,
		UpdatedAt: now,
	}
	for _, e := range spec.Entries {
		if !e.IsDir {
			t.TotalBytes += e.Size
		}
	}
	if err := m.cfg.Store.SaveTask(t); err != nil {
		return nil, false, err
	}

	m.enqueue(id)
	view, err := m.View(id)
	return view, false, err
}

// isReusable reports whether a dedup match should be returned instead of
// creating a new task: anything still in flight, or a succeeded archive that
// has not expired.
func (m *Manager) isReusable(t *Task) bool {
	switch t.Status {
	case StatusQueued, StatusRunning:
		return true
	case StatusSucceeded:
		return t.ExpiresAt == nil || m.cfg.Now().Before(*t.ExpiresAt)
	default:
		return false
	}
}

// View returns the freshest available copy of a task (live progress if the
// worker is running, otherwise the persisted record). The returned task and
// its Entries slice must be treated as read-only by callers.
func (m *Manager) View(id string) (*Task, error) {
	if v, ok := m.runs.Load(id); ok {
		rs := v.(*runState)
		rs.mu.Lock()
		defer rs.mu.Unlock()
		if rs.snapshot != nil {
			return snapshotTask(rs.snapshot), nil
		}
		return snapshotTask(rs.task), nil
	}
	return m.cfg.Store.GetTask(id)
}

// GetForUser returns a task only when it belongs to userID. An ownership
// mismatch is reported as ErrNotOwned; callers typically map both
// ErrNotFound and ErrNotOwned to 404 to avoid enumerating task IDs.
func (m *Manager) GetForUser(id string, userID uint) (*Task, error) {
	t, err := m.View(id)
	if err != nil {
		return nil, err
	}
	if t.UserID != userID {
		return nil, ErrNotOwned
	}
	return t, nil
}

// ListForUser returns the user's tasks, overlaying live progress.
func (m *Manager) ListForUser(userID uint) ([]*Task, error) {
	tasks, err := m.cfg.Store.ListTasksByUser(userID)
	if err != nil {
		return nil, err
	}
	byID := make(map[string]*Task, len(tasks))
	for _, t := range tasks {
		byID[t.ID] = t
	}
	m.runs.Range(func(k, v any) bool {
		id := k.(string)
		rs := v.(*runState)
		rs.mu.Lock()
		live := snapshotTask(rs.task)
		if rs.snapshot != nil {
			live = snapshotTask(rs.snapshot)
		}
		rs.mu.Unlock()
		if live.UserID == userID {
			byID[id] = live
		}
		return true
	})
	out := make([]*Task, 0, len(byID))
	for _, t := range byID {
		out = append(out, t)
	}
	sortTasksNewestFirst(out)
	return out, nil
}

// Cancel stops a queued/running task. The task record becomes canceled, any
// partial artifact is removed by the worker, and the call waits for the
// worker to wind down so a subsequent Retry cannot race the old run. Cancel
// of an already-canceled task is idempotent.
func (m *Manager) Cancel(id string, userID uint) (*Task, error) {
	// The transition lock serializes against the worker's terminal commit so
	// a cancel arriving in the exact completion window cannot clobber a
	// succeeded record (or vice versa).
	lock := m.taskLock(id)
	lock.Lock()
	t, err := m.cfg.Store.GetTask(id)
	if err != nil {
		lock.Unlock()
		return nil, err
	}
	if t.UserID != userID {
		lock.Unlock()
		return nil, ErrNotOwned
	}

	switch t.Status {
	case StatusCanceled:
		lock.Unlock()
		return m.cfg.Store.GetTask(id)
	case StatusQueued, StatusRunning:
		now := m.cfg.Now()
		t.Status = StatusCanceled
		t.UpdatedAt = now
		if err := m.cfg.Store.SaveTask(t); err != nil {
			lock.Unlock()
			return nil, err
		}
		lock.Unlock()

		// Signal and wait outside the transition lock: the worker's terminal
		// commit takes the same lock briefly.
		if v, ok := m.runs.Load(id); ok {
			rs := v.(*runState)
			rs.cancel()
			select {
			case <-rs.done:
			case <-time.After(10 * time.Second):
				log.Printf("archivejob: cancel %s did not finish within 10s", id)
			}
		} else {
			// The goroutine has not registered its run state yet (or already
			// exited). The run re-reads the persisted status and aborts.
			m.removeArtifactFiles(id)
		}
		// Return the authoritative persisted state, not a possibly stale
		// in-memory progress snapshot.
		return m.cfg.Store.GetTask(id)
	case StatusSucceeded:
		lock.Unlock()
		return nil, ErrConflict
	default: // failed or expired
		lock.Unlock()
		return nil, ErrConflict
	}
}

// Retry re-queues a failed, canceled or expired task under the SAME ID. The
// single artifact path is reused (temporary file + atomic rename), so retry
// can never leave two downloadable results. Active tasks are returned
// unchanged.
func (m *Manager) Retry(id string, userID uint) (*Task, error) {
	t, err := m.cfg.Store.GetTask(id)
	if err != nil {
		return nil, err
	}
	if t.UserID != userID {
		return nil, ErrNotOwned
	}

	switch t.Status {
	case StatusQueued, StatusRunning:
		return m.View(id)
	case StatusFailed, StatusCanceled, StatusExpired:
		if v, ok := m.runs.Load(id); ok {
			rs := v.(*runState)
			select {
			case <-rs.done:
			case <-time.After(5 * time.Second):
			}
		}
		m.removeArtifactFiles(id)

		now := m.cfg.Now()
		t.Status = StatusQueued
		t.Error = ""
		t.Processed = 0
		t.ProcessedBytes = 0
		t.ArtifactSize = 0
		t.Attempt++
		t.StartedAt = nil
		t.FinishedAt = nil
		t.ExpiresAt = nil
		t.UpdatedAt = now
		if err := m.cfg.Store.SaveTask(t); err != nil {
			return nil, err
		}
		m.enqueue(id)
		return m.View(id)
	case StatusSucceeded:
		return nil, ErrConflict
	default:
		return nil, ErrConflict
	}
}

// Delete removes a task record and its artifacts. Active tasks are canceled
// first.
func (m *Manager) Delete(id string, userID uint) error {
	t, err := m.cfg.Store.GetTask(id)
	if err != nil {
		return err
	}
	if t.UserID != userID {
		return ErrNotOwned
	}
	if t.Status == StatusQueued || t.Status == StatusRunning {
		if _, err := m.Cancel(id, userID); err != nil && !errors.Is(err, ErrConflict) {
			return err
		}
	}
	m.removeArtifactFiles(id)
	return m.cfg.Store.DeleteTask(id)
}

// ClaimedArchive is a ready artifact opened for streaming. The caller must
// close File.
type ClaimedArchive struct {
	Task *Task
	File *os.File
}

// OpenForDownload validates ownership, state and TTL and opens the finalized
// artifact. The HTTP layer additionally re-checks the caller's current
// download permission and rules.
func (m *Manager) OpenForDownload(id string, userID uint) (*ClaimedArchive, error) {
	t, err := m.cfg.Store.GetTask(id)
	if err != nil {
		return nil, err
	}
	if t.UserID != userID {
		return nil, ErrNotOwned
	}
	if t.Status == StatusExpired || (t.ExpiresAt != nil && m.cfg.Now().After(*t.ExpiresAt)) {
		m.expireTask(t)
		return nil, ErrExpired
	}
	if t.Status != StatusSucceeded {
		return nil, ErrNotReady
	}

	f, err := os.Open(m.ArtifactPath(id))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			// Record says succeeded but the artifact is gone (external
			// cleanup / lost volume): treat as expired rather than serving a
			// missing file.
			m.expireTask(t)
			return nil, ErrExpired
		}
		return nil, err
	}
	return &ClaimedArchive{Task: t, File: f}, nil
}

// Sweep reclaims expired succeeded archives. It is invoked periodically and
// is also exposed for tests.
func (m *Manager) Sweep(_ context.Context) {
	tasks, err := m.cfg.Store.ListAllTasks()
	if err != nil {
		log.Printf("archivejob: sweep list failed: %v", err)
		return
	}
	now := m.cfg.Now()
	for _, t := range tasks {
		if t.Status == StatusSucceeded && t.ExpiresAt != nil && now.After(*t.ExpiresAt) {
			m.expireTask(t)
		}
	}
}

func (m *Manager) expireTask(t *Task) {
	m.removeArtifactFiles(t.ID)
	t.Status = StatusExpired
	t.UpdatedAt = m.cfg.Now()
	if err := m.cfg.Store.SaveTask(t); err != nil {
		log.Printf("archivejob: mark %s expired failed: %v", t.ID, err)
	}
}

// Close stops the sweeper and cancels in-flight builds, waiting briefly for
// workers to wind down. Persisted state and finalized artifacts are left in
// place; NewManager.recoverFromRestart reconciles them on the next start.
func (m *Manager) Close() error {
	if m.closed.CompareAndSwap(false, true) {
		m.cancelRoot()
	}
	done := make(chan struct{})
	go func() {
		m.wg.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		log.Printf("archivejob: close timed out waiting for workers")
	}
	return nil
}

func (m *Manager) sweepLoop() {
	defer m.wg.Done()
	ticker := time.NewTicker(m.cfg.SweepInterval)
	defer ticker.Stop()
	for {
		select {
		case <-m.rootCtx.Done():
			return
		case <-ticker.C:
			m.Sweep(m.rootCtx)
		}
	}
}

// enqueue starts a worker goroutine that acquires the concurrency semaphore.
func (m *Manager) enqueue(id string) {
	m.wg.Add(1)
	go func() {
		defer m.wg.Done()
		select {
		case m.sem <- struct{}{}:
			defer func() { <-m.sem }()
		case <-m.rootCtx.Done():
			return
		}
		m.run(id)
	}()
}

// recoverFromRestart reconciles tasks left behind by a process exit.
func (m *Manager) recoverFromRestart() {
	tasks, err := m.cfg.Store.ListAllTasks()
	if err != nil {
		log.Printf("archivejob: recovery list failed: %v", err)
		return
	}
	now := m.cfg.Now()
	for _, t := range tasks {
		switch t.Status {
		case StatusQueued, StatusRunning:
			// The process that owned these jobs is gone. Never leave a task
			// looking live and never leave a half/possibly-final artifact
			// beside the record: the user retries the same ID and gets exactly
			// one fresh result.
			t.Status = StatusFailed
			t.Error = "任务因服务重启而中断，请重试"
			finished := now
			t.FinishedAt = &finished
			t.UpdatedAt = now
			if err := m.cfg.Store.SaveTask(t); err != nil {
				log.Printf("archivejob: recovery mark %s failed: %v", t.ID, err)
			}
			m.removeArtifactFiles(t.ID)
		case StatusSucceeded:
			if t.ExpiresAt != nil && now.After(*t.ExpiresAt) {
				m.expireTask(t)
			}
		case StatusFailed, StatusCanceled, StatusExpired:
			_ = os.Remove(m.tempPath(t.ID))
		}
	}

	// Remove orphaned temp files from crashed builds.
	entries, err := os.ReadDir(m.cfg.Dir)
	if err != nil {
		return
	}
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		name := e.Name()
		if len(name) > 1 && name[0] == '.' && filepath.Ext(name) == ".tmp" {
			_ = os.Remove(filepath.Join(m.cfg.Dir, name))
		}
	}
}

// run executes one task. It is the only writer of the task's terminal state
// (apart from the Cancel path, which persists canceled before signaling).
func (m *Manager) run(id string) {
	t, err := m.cfg.Store.GetTask(id)
	if err != nil {
		log.Printf("archivejob: run load %s: %v", id, err)
		return
	}

	ctx, cancel := context.WithCancel(m.rootCtx)
	rs := &runState{
		task:     t,
		cancel:   cancel,
		done:     make(chan struct{}),
		snapshot: snapshotTask(t),
	}
	m.runs.Store(id, rs)
	defer func() {
		// Only remove our own registration: a Retry may already have stored a
		// fresh runState for the same id by the time this old run unwinds.
		if cur, ok := m.runs.Load(id); ok && cur == rs {
			m.runs.Delete(id)
		}
	}()
	defer close(rs.done)
	defer cancel()

	// A cancel may have landed between Create/Retry enqueue and this goroutine
	// registering. The persisted record is authoritative.
	if t.Status == StatusCanceled {
		_ = os.Remove(m.tempPath(id))
		return
	}
	if t.Status != StatusQueued && t.Status != StatusRunning {
		return
	}

	fu, err := m.cfg.LoadUser(t.UserID)
	if err != nil {
		m.failTask(rs, t, fmt.Errorf("加载用户失败: %w", err))
		return
	}
	if fu == nil || fu.Fs == nil {
		m.failTask(rs, t, errors.New("用户文件系统不可用"))
		return
	}
	if !fu.Download {
		m.failTask(rs, t, errors.New("用户的下载权限已被撤销，归档任务终止"))
		return
	}

	now := m.cfg.Now()
	t.Status = StatusRunning
	t.StartedAt = &now
	t.UpdatedAt = now
	m.persistProgress(rs, t)

	tmpPath := m.tempPath(id)
	f, err := os.OpenFile(tmpPath, os.O_CREATE|os.O_WRONLY|os.O_EXCL, 0o600)
	if err != nil {
		m.failTask(rs, t, fmt.Errorf("创建归档临时文件失败: %w", err))
		return
	}

	zw := zip.NewWriter(f)
	onProgress := func(done int, processedBytes int64) {
		rs.mu.Lock()
		t.Processed = done
		t.ProcessedBytes = processedBytes
		t.UpdatedAt = m.cfg.Now()
		rs.snapshot = snapshotTask(t)
		rs.mu.Unlock()
	}
	buildErr := buildZip(ctx, fu.Fs, t, zw, m.cfg.EntryHook, onProgress)
	if buildErr == nil {
		buildErr = zw.Close()
	} else {
		// Best-effort close to release resources; the temp file is discarded.
		_ = zw.Close()
	}
	if syncErr := f.Sync(); buildErr == nil && syncErr != nil {
		buildErr = syncErr
	}
	if closeErr := f.Close(); buildErr == nil && closeErr != nil {
		buildErr = closeErr
	}

	if buildErr != nil {
		_ = os.Remove(tmpPath)
		// If cancellation was requested, the Cancel handler already persisted
		// StatusCanceled; do not overwrite it with failed.
		if m.persistedStatus(id) == StatusCanceled || errors.Is(buildErr, context.Canceled) || errors.Is(buildErr, context.DeadlineExceeded) {
			return
		}
		m.failTask(rs, t, buildErr)
		return
	}

	// Honor a cancel that arrived while the final entries were being written.
	if ctx.Err() != nil || m.persistedStatus(id) == StatusCanceled {
		_ = os.Remove(tmpPath)
		return
	}

	finalPath := m.ArtifactPath(id)
	if err := os.Rename(tmpPath, finalPath); err != nil {
		_ = os.Remove(tmpPath)
		m.failTask(rs, t, fmt.Errorf("发布归档文件失败: %w", err))
		return
	}

	fi, err := os.Stat(finalPath)
	if err != nil {
		m.failTask(rs, t, fmt.Errorf("统计归档文件失败: %w", err))
		return
	}

	finished := m.cfg.Now()
	expires := finished.Add(m.cfg.TTL)

	// Commit the terminal state under the same transition lock Cancel uses.
	// Re-check the persisted status here: a cancel committed while the archive
	// was being finalized must win, and the renamed artifact must be discarded
	// so a canceled task can never leave a downloadable result behind.
	commitLock := m.taskLock(id)
	commitLock.Lock()
	if m.persistedStatus(id) == StatusCanceled {
		commitLock.Unlock()
		_ = os.Remove(finalPath)
		return
	}
	t.Status = StatusSucceeded
	t.ArtifactSize = fi.Size()
	t.FinishedAt = &finished
	t.ExpiresAt = &expires
	t.Error = ""
	t.UpdatedAt = finished
	if err := m.cfg.Store.SaveTask(t); err != nil {
		log.Printf("archivejob: persist success %s: %v", id, err)
	}
	commitLock.Unlock()

	rs.mu.Lock()
	rs.snapshot = snapshotTask(t)
	rs.mu.Unlock()
	log.Printf("archivejob: task %s succeeded (%d entries, %d bytes)", id, t.Total, t.ArtifactSize)
}

// persistProgress updates the live snapshot and best-effort persists the
// running state. Progress reads are served from the in-memory snapshot.
func (m *Manager) persistProgress(rs *runState, t *Task) {
	rs.mu.Lock()
	rs.snapshot = snapshotTask(t)
	rs.mu.Unlock()
	if err := m.cfg.Store.SaveTask(t); err != nil {
		log.Printf("archivejob: persist task %s progress: %v", t.ID, err)
	}
}

// failTask marks the task failed with a clear reason, removes any temp file
// and updates the live snapshot. The transition lock prevents racing a
// Cancel that committed first.
func (m *Manager) failTask(rs *runState, t *Task, cause error) {
	_ = os.Remove(m.tempPath(t.ID))

	lock := m.taskLock(t.ID)
	lock.Lock()
	defer lock.Unlock()
	if m.persistedStatus(t.ID) == StatusCanceled {
		return
	}

	finished := m.cfg.Now()
	t.Status = StatusFailed
	t.Error = truncateError(cause.Error())
	t.FinishedAt = &finished
	t.UpdatedAt = finished
	rs.mu.Lock()
	rs.snapshot = snapshotTask(t)
	rs.mu.Unlock()
	if err := m.cfg.Store.SaveTask(t); err != nil {
		log.Printf("archivejob: persist failure %s: %v", t.ID, err)
	}
	log.Printf("archivejob: task %s failed: %v", t.ID, cause)
}

func (m *Manager) persistedStatus(id string) Status {
	t, err := m.cfg.Store.GetTask(id)
	if err != nil {
		return ""
	}
	return t.Status
}
