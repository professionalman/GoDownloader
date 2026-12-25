package job

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"downloader/internal/networkpolicy"
	"downloader/internal/sharelink"
)

// listQueue is a fakeQueueRepo whose List returns its entries (sorted by position), with injectable failures.
type listQueue struct {
	*fakeQueueRepo
	listErr    error
	reorderErr error
	enqueueErr error
	reordered  []string
}

func newListQueue() *listQueue {
	return &listQueue{fakeQueueRepo: &fakeQueueRepo{entries: map[string]*QueueEntry{}}}
}

func (q *listQueue) List(context.Context) ([]QueuedJob, error) {
	if q.listErr != nil {
		return nil, q.listErr
	}
	out := make([]QueuedJob, 0, len(q.entries))
	for id, e := range q.entries {
		out = append(out, QueuedJob{JobID: id, Position: e.Position, Action: e.Action})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].JobID < out[j].JobID })
	return out, nil
}
func (q *listQueue) Reorder(_ context.Context, _ JobPriority, ids []string) error {
	q.reordered = ids
	return q.reorderErr
}
func (q *listQueue) Enqueue(ctx context.Context, e *QueueEntry) error {
	if q.enqueueErr != nil {
		return q.enqueueErr
	}
	return q.fakeQueueRepo.Enqueue(ctx, e)
}

func TestCov_ManagerSettersAndAccessors(t *testing.T) {
	m, _, _, cleanup, _ := setupManagerTest(t)
	defer cleanup()
	for in, want := range map[int]int{0: 300, 5000: 3600, 42: 42} {
		m.SetMetadataTimeoutSeconds(in)
		if got := m.getMetadataTimeoutSeconds(); got != want {
			t.Errorf("timeout(%d)=%d want %d", in, got, want)
		}
	}
	m.metadataTimeoutSeconds = 0
	if m.getMetadataTimeoutSeconds() != 300 {
		t.Fatal("zero timeout must default")
	}
	if m.GetDefaultDownloadDir() != m.downloadDir || m.GetEffectiveDefaultDownloadDir(context.Background()) != m.downloadDir {
		t.Fatal("download dir accessors mismatch")
	}
	m.SetSettingsService(newSettingsSvc(t, 0))
	if m.GetEffectiveDefaultDownloadDir(context.Background()) == "" {
		t.Fatal("settings-backed default dir must not be empty")
	}
	m.SetCategoryRepository(&dummyCatRepo{})
	if m.categoryRepo == nil {
		t.Fatal("category repo not set")
	}
	m.SetTrackerEntryProvider(nil)
	m.SetSharedDataCleanupAllowed(false)
	if !m.skipSharedDataCleanup {
		t.Fatal("shared cleanup flag not inverted")
	}
	if w := m.BackgroundWorkers(); w.Scheduler || w.Monitor || w.Reconciler {
		t.Fatalf("no workers running: %+v", w)
	}
	sched := NewScheduler(m.repo, &fakeQueueRepo{}, func(context.Context) int { return 1 }, nil)
	m.SetScheduler(sched)
	gov := NewResourceGovernor(DefaultResourceGovernorConfig())
	m.SetResourceGovernor(gov)
	if m.GetScheduler() != sched || sched.GetResourceGovernor() != gov || m.GetResourceGovernor() != gov {
		t.Fatal("governor must propagate to the scheduler")
	}
	if firstNonNilNetwork(nil, &networkpolicy.JobNetworkPolicyOverride{}) == nil || firstNonNilSeeding(&networkpolicy.SeedingPolicy{}, nil) == nil ||
		len(firstNonEmptyTrackers(nil, []string{"x"})) != 1 || len(firstNonEmptyTrackers([]string{"a", "b"}, nil)) != 2 {
		t.Fatal("first-non-nil helpers mismatch")
	}
	if !isPathInsideDir(filepath.Join(m.downloadDir, "a"), m.downloadDir) || isPathInsideDir(filepath.Dir(m.downloadDir), m.downloadDir) {
		t.Fatal("isPathInsideDir mismatch")
	}
}

func TestCov_CursorFallbacks(t *testing.T) {
	m, _, _, cleanup, _ := setupManagerTest(t)
	defer cleanup()
	exec := newCovExecRepo()
	m.SetExecutionRepository(exec)
	//nolint:staticcheck // nil ctx is explicitly handled by the API
	if got := m.AdvanceEventCursor(nil); got != 1 || m.GetCurrentCursor(nil) != 1 {
		t.Fatalf("exec-backed cursor mismatch: %d", got)
	}
	exec.cursorErr = errors.New("db")
	if got := m.AdvanceEventCursor(context.Background()); got != 1 {
		t.Fatalf("fallback cursor should start at 1, got %d", got)
	}
	if got := m.GetCurrentCursor(context.Background()); got != 1 {
		t.Fatalf("fallback current cursor = %d", got)
	}
}

func TestCov_CreateValidationAndFallback(t *testing.T) {
	ctx := context.Background()
	m, _, bus, cleanup, _ := setupManagerTest(t)
	defer cleanup()
	_, err := m.Create(ctx, "https://example.com/a.zip", "urgent")
	requireAppCode(t, err, ErrInvalidPriority)
	_, err = m.CreateWithOptions(ctx, "", CreateOptions{})
	requireAppCode(t, err, ErrInvalidURL)
	_, err = m.CreateWithOptions(ctx, "https://drive.google.com/drive/folders/1RWyS2BpmLiaiWmlkkk-IvY1wHb-O2AcO", CreateOptions{})
	requireAppCode(t, err, ErrInvalidURL)
	_, err = m.CreateWithOptions(ctx, "https://example.com/a.zip", CreateOptions{Priority: "urgent"})
	requireAppCode(t, err, ErrInvalidPriority)

	j, err := m.Create(ctx, "https://example.com/b.zip", JobPriorityHigh)
	if err != nil || j.Priority != JobPriorityHigh || j.Status != StatusDownloading {
		t.Fatalf("high priority create failed: %+v %v", j, err)
	}

	// Engine missing in the scheduler-less fallback: job persisted as FAILED.
	delete(m.engines.(*fakeEngineRegistry).engines, "aria2")
	j, err = m.Create(ctx, "https://example.com/c.zip")
	if err != nil || j.Status != StatusFailed || !strings.Contains(j.Error, "not available") || countEvents(bus, EventJobFailed, j.ID) != 1 {
		t.Fatalf("missing engine must fail the job: %+v %v", j, err)
	}
}

func TestCreateBatchOfASharedFolder(t *testing.T) {
	ctx := context.Background()
	m, _, _, cleanup, _ := setupManagerTest(t)
	defer cleanup()
	m.SetQueueRepository(&fakeQueueRepo{entries: map[string]*QueueEntry{}})
	m.SetScheduler(NewScheduler(m.repo, &fakeQueueRepo{}, func(context.Context) int { return 1 }, nil))
	dir := t.TempDir()
	const link = "https://drive.google.com/file/d/1RWyS2BpmLiaiWmlkkk-IvY1wHb-O2AcO/view"
	resp, err := m.CreateBatch(ctx, CreateBatchRequest{DestinationDir: dir, Inputs: []BatchInput{
		{Source: link, Name: "one.mp4", Subfolder: "Course/Week 1"},
		{Source: link, Name: `..\..\evil.exe`, Subfolder: `..\../C:\Windows/NUL`},
		{Source: link},
	}})
	if err != nil || resp.Created != 3 {
		t.Fatalf("%+v, %v", resp, err)
	}
	for i, want := range []struct{ name, dir string }{
		{"one.mp4", filepath.Join(dir, "Course", "Week 1")},
		{"evil.exe", filepath.Join(dir, ".._", "C__Windows", "_NUL")},
		{"Google Drive file", dir},
	} {
		if j := resp.Items[i].Job; j.Name != want.name || j.DestinationDir != want.dir {
			t.Errorf("%d: %q in %s, want %q in %s", i, j.Name, j.DestinationDir, want.name, want.dir)
		}
	}
}

type folderEngine struct {
	*fakeEngine
	runtime *networkpolicy.RuntimePolicy
}

func (e *folderEngine) ListFolder(_ context.Context, runtime *networkpolicy.RuntimePolicy, _ string) (*sharelink.Folder, error) {
	e.runtime = runtime
	return &sharelink.Folder{Name: "Course"}, nil
}

func TestListFolder(t *testing.T) {
	ctx := context.Background()
	m, _, _, cleanup, _ := setupManagerTest(t)
	defer cleanup()
	const folder = "https://drive.google.com/drive/folders/1RWyS2BpmLiaiWmlkkk-IvY1wHb-O2AcO"
	_, err := m.ListFolder(ctx, "https://example.com/")
	requireAppCode(t, err, ErrInvalidURL)
	engines := m.engines.(*fakeEngineRegistry).engines
	delete(engines, string(EngineFamilyNativeHTTP))
	_, err = m.ListFolder(ctx, folder)
	requireAppCode(t, err, ErrEngineError)
	engines[string(EngineFamilyNativeHTTP)] = &folderEngine{}
	if got, err := m.ListFolder(ctx, folder); err != nil || got.Name != "Course" {
		t.Fatalf("%+v, %v", got, err)
	}
}

func TestCov_CreateBatch(t *testing.T) {
	ctx := context.Background()
	m, _, _, cleanup, _ := setupManagerTest(t)
	defer cleanup()
	m.SetQueueRepository(&fakeQueueRepo{entries: map[string]*QueueEntry{}})
	sched := NewScheduler(m.repo, &fakeQueueRepo{}, func(context.Context) int { return 1 }, nil)
	m.SetScheduler(sched)

	_, err := m.CreateBatch(ctx, CreateBatchRequest{})
	requireAppCode(t, err, ErrInvalidRequest)
	big := make([]string, 101)
	for i := range big {
		big[i] = fmt.Sprintf("https://example.com/%d", i)
	}
	_, err = m.CreateBatch(ctx, CreateBatchRequest{Sources: big})
	requireAppCode(t, err, ErrBatchLimitExceeded)

	resp, err := m.CreateBatch(ctx, CreateBatchRequest{
		Sources:  []string{"https://example.com/one.zip", "  ", "not-a-url"},
		Priority: JobPriorityLow,
	})
	if err != nil {
		t.Fatal(err)
	}
	if resp.Created != 1 || resp.Failed != 2 || len(resp.Items) != 3 || !strings.HasPrefix(resp.BatchID, "batch_") {
		t.Fatalf("unexpected batch response %+v", resp)
	}
	if resp.Items[0].Job == nil || resp.Items[0].Job.Priority != JobPriorityLow || resp.Items[0].Job.Status != StatusQueued || resp.Items[0].Job.BatchID != resp.BatchID {
		t.Fatalf("first item must be a queued low-priority job: %+v", resp.Items[0].Job)
	}
	if resp.Items[1].Error == nil || resp.Items[1].Error.Code != ErrInvalidURL || resp.Items[2].Error == nil {
		t.Fatalf("invalid items must carry errors: %+v", resp.Items)
	}
	if len(sched.kickCh) != 1 {
		t.Fatal("batch must kick the scheduler")
	}

	// Explicit inputs: per-input priority wins, empty priority defaults to normal.
	resp, err = m.CreateBatch(ctx, CreateBatchRequest{Inputs: []BatchInput{
		{Source: "https://example.com/x.zip", Priority: JobPriorityHigh},
		{Source: "https://example.com/y.zip"},
	}})
	if err != nil || resp.Created != 2 || resp.Items[0].Job.Priority != JobPriorityHigh || resp.Items[1].Job.Priority != JobPriorityNormal {
		t.Fatalf("explicit inputs mismatch: %+v %v", resp, err)
	}
}

func TestCov_BulkAction(t *testing.T) {
	ctx := context.Background()
	m, _, _, cleanup, _ := setupManagerTest(t)
	defer cleanup()
	_, err := m.BulkAction(ctx, BulkActionRequest{Action: "explode", JobIDs: []string{"a"}})
	requireAppCode(t, err, ErrUnsupportedAction)
	_, err = m.BulkAction(ctx, BulkActionRequest{Action: "pause"})
	requireAppCode(t, err, ErrInvalidRequest)
	_, err = m.BulkAction(ctx, BulkActionRequest{Action: "pause", JobIDs: make([]string, 101)})
	requireAppCode(t, err, ErrBatchLimitExceeded)

	repo := m.repo.(*fakeJobRepository)
	_ = repo.Create(ctx, &Job{ID: "q", Engine: "aria2", Status: StatusQueued})
	for _, action := range []string{"pause", "resume", "cancel", "retry", "RUN-NOW"} {
		resp, err := m.BulkAction(ctx, BulkActionRequest{Action: action, JobIDs: []string{"missing", "missing", ""}})
		if err != nil {
			t.Fatal(err)
		}
		if resp.Failed != 1 || resp.Succeeded != 0 || len(resp.Results) != 1 || resp.Results[0].Error.Code != ErrJobNotFound {
			t.Fatalf("%s: duplicates/blank ids must collapse to one failure: %+v", action, resp)
		}
	}
	resp, err := m.BulkAction(ctx, BulkActionRequest{Action: "run_now", JobIDs: []string{"q"}})
	if err != nil || resp.Succeeded != 1 || !resp.Results[0].Success || resp.Results[0].Job.ID != "q" {
		t.Fatalf("run_now on queued job must succeed: %+v %v", resp, err)
	}
	// A non-AppError is wrapped as an internal error.
	m.repo = &covRepo{fakeJobRepository: repo, getErr: errors.New("db")}
	resp, _ = m.BulkAction(ctx, BulkActionRequest{Action: "cancel", JobIDs: []string{"q"}})
	if resp.Results[0].Error == nil || resp.Results[0].Error.Code != ErrInternalError {
		t.Fatalf("plain errors must map to internal error: %+v", resp.Results[0])
	}
}

func TestCov_ResumeBranches(t *testing.T) {
	ctx := context.Background()
	setup := func(t *testing.T, j *Job) (*Manager, *fakeJobRepository, *fakeEngine, *fakeTorrentEngine) {
		m, eng, _, cleanup, te := setupManagerTest(t)
		t.Cleanup(cleanup)
		repo := m.repo.(*fakeJobRepository)
		if j != nil {
			_ = repo.Create(ctx, j)
		}
		return m, repo, eng, te
	}

	m, _, _, _ := setup(t, &Job{ID: "sel", Status: StatusAwaitingSelection})
	_, err := m.Resume(ctx, "missing")
	requireAppCode(t, err, ErrJobNotFound)
	_, err = m.Resume(ctx, "sel")
	requireAppCode(t, err, ErrInvalidJobState)

	// Queue read failure / entry update failure / enqueue failure.
	m, _, _, _ = setup(t, &Job{ID: "p", Engine: "aria2", Status: StatusPaused})
	q := newListQueue()
	q.getErr = errors.New("db")
	m.SetQueueRepository(q)
	_, err = m.Resume(ctx, "p")
	requireAppCode(t, err, ErrInternalError)
	q.getErr = nil
	q.entries["p"] = &QueueEntry{JobID: "p", Action: QueueActionStart}
	q.enqueueErr = errors.New("db")
	_, err = m.Resume(ctx, "p")
	requireAppCode(t, err, ErrInternalError)
	delete(q.entries, "p")
	_, err = m.Resume(ctx, "p")
	requireAppCode(t, err, ErrInternalError)

	// Persistence failure removes the queue entry again.
	m, repo, _, _ := setup(t, &Job{ID: "p", Engine: "aria2", Status: StatusPaused})
	q = newListQueue()
	m.SetQueueRepository(q)
	repo.updateErr = errors.New("db")
	if _, err := m.Resume(ctx, "p"); err == nil || len(q.entries) != 0 {
		t.Fatalf("update failure must roll back the queue entry: %v %v", err, q.entries)
	}

	// Fallback: engine missing.
	m, _, _, _ = setup(t, &Job{ID: "p", Engine: "ghost", Status: StatusPaused})
	_, err = m.Resume(ctx, "p")
	requireAppCode(t, err, ErrEngineError)

	// Fallback: resume engine error.
	m, _, eng, _ := setup(t, &Job{ID: "p", Engine: "aria2", EngineID: "g", Status: StatusPaused})
	eng.resumeFunc = func(context.Context, *Job) error { return errors.New("rpc") }
	_, err = m.Resume(ctx, "p")
	requireAppCode(t, err, ErrEngineError)

	// Fallback: queued start action with a direct engine (start error, then success).
	m, repo, eng, _ = setup(t, &Job{ID: "p", Engine: "aria2", Status: StatusPaused})
	q = newListQueue()
	q.entries["p"] = &QueueEntry{JobID: "p", Action: QueueActionStart}
	m.SetQueueRepository(q)
	eng.startFunc = func(context.Context, *Job, string) (string, error) { return "", errors.New("refused") }
	_, err = m.Resume(ctx, "p")
	requireAppCode(t, err, ErrEngineError)
	eng.startFunc = nil
	_ = repo.Update(ctx, &Job{ID: "p", Engine: "aria2", Status: StatusPaused})
	j, err := m.Resume(ctx, "p")
	if err != nil || j.Status != StatusDownloading || j.EngineID != "fake-gid-123" || len(q.entries) != 0 {
		t.Fatalf("start action must start the engine: %+v %v", j, err)
	}

	// Fallback torrent start: StartDownload error, confirm failure, success.
	tj := &Job{ID: "t", Type: TypeTorrent, Engine: "qbittorrent", EngineID: "h", Status: StatusPaused}
	m, repo, _, te := setup(t, tj)
	q = newListQueue()
	q.entries["t"] = &QueueEntry{JobID: "t", Action: QueueActionStart}
	m.SetQueueRepository(q)
	te.startDownloadFunc = func(string) error { return errors.New("qb down") }
	_, err = m.Resume(ctx, "t")
	requireAppCode(t, err, ErrEngineError)
	te.startDownloadFunc = nil
	te.statusFunc = func(context.Context, *Job) (*EngineStatus, error) {
		return &EngineStatus{Status: StatusFailed, RawState: "error"}, nil
	}
	_ = repo.Update(ctx, tj)
	_, err = m.Resume(ctx, "t")
	if err == nil || !strings.Contains(err.Error(), "confirm torrent start") {
		t.Fatalf("expected confirm failure, got %v", err)
	}
	// Torrent resume path (resume action) confirm failure.
	q.entries["t"] = &QueueEntry{JobID: "t", Action: QueueActionResume}
	_ = repo.Update(ctx, tj)
	_, err = m.Resume(ctx, "t")
	if err == nil || !strings.Contains(err.Error(), "confirm torrent resume") {
		t.Fatalf("expected resume confirm failure, got %v", err)
	}
	// Torrent engine without ITorrentEngine support on the start path.
	m.engines.(*fakeEngineRegistry).engines["qbittorrent"] = &fakeEngine{}
	q.entries["t"] = &QueueEntry{JobID: "t", Action: QueueActionStart}
	_ = repo.Update(ctx, tj)
	_, err = m.Resume(ctx, "t")
	requireAppCode(t, err, ErrEngineError)
}

func TestCov_ConfirmTorrentEngineActive(t *testing.T) {
	m, _, _, cleanup, te := setupManagerTest(t)
	defer cleanup()
	j := &Job{ID: "t", EngineID: "h"}
	te.statusFunc = func(context.Context, *Job) (*EngineStatus, error) {
		return &EngineStatus{Status: StatusCancelled, Error: "removed by user"}, nil
	}
	if err := m.confirmTorrentEngineActive(context.Background(), j, te, 0); err == nil || err.Error() != "removed by user" {
		t.Fatalf("engine error must surface, got %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := m.confirmTorrentEngineActive(ctx, j, te, time.Second); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled ctx must abort, got %v", err)
	}
	te.statusFunc = func(context.Context, *Job) (*EngineStatus, error) {
		return &EngineStatus{Status: StatusPaused, RawState: "pausedDL"}, nil
	}
	if err := m.confirmTorrentEngineActive(context.Background(), j, te, time.Millisecond); err == nil || !strings.Contains(err.Error(), "pausedDL") {
		t.Fatalf("timeout must report the last state, got %v", err)
	}
}

func TestCov_RetryBranches(t *testing.T) {
	ctx := context.Background()
	m, eng, bus, cleanup, _ := setupManagerTest(t)
	defer cleanup()
	repo := m.repo.(*fakeJobRepository)
	_, err := m.Retry(ctx, "missing")
	requireAppCode(t, err, ErrJobNotFound)
	_ = repo.Create(ctx, &Job{ID: "an", Status: StatusAnalyzing})
	_ = repo.Create(ctx, &Job{ID: "sel", Status: StatusAwaitingSelection})
	_ = repo.Create(ctx, &Job{ID: "dl", Status: StatusDownloading})
	for _, id := range []string{"an", "sel", "dl"} {
		_, err := m.Retry(ctx, id)
		requireAppCode(t, err, ErrInvalidJobState)
	}

	// Media retry: persistence failure.
	_ = repo.Create(ctx, &Job{ID: "media", Type: TypeMedia, Engine: "ytdlp", Status: StatusFailed})
	repo.updateErr = errors.New("db")
	_, err = m.Retry(ctx, "media")
	requireAppCode(t, err, ErrInternalError)
	repo.updateErr = nil

	// Direct retry without scheduler: engine start failure persists FAILED.
	_ = repo.Create(ctx, &Job{ID: "d", Type: TypeDownload, Engine: "aria2", Status: StatusFailed, Source: "https://e.example/x"})
	eng.startFunc = func(context.Context, *Job, string) (string, error) { return "", errors.New("refused") }
	j, err := m.Retry(ctx, "d")
	if err != nil || j.Status != StatusFailed || !strings.Contains(j.Error, "refused") || countEvents(bus, EventJobFailed, "d") != 1 {
		t.Fatalf("start failure must persist FAILED: %+v %v", j, err)
	}
	// Engine missing.
	_ = repo.Create(ctx, &Job{ID: "g", Type: TypeDownload, Engine: "ghost", Status: StatusFailed})
	j, err = m.Retry(ctx, "g")
	if err != nil || j.Status != StatusFailed || !strings.Contains(j.Error, "not available") {
		t.Fatalf("missing engine must fail: %+v %v", j, err)
	}
	// Queue: previous retry count increments; enqueue failure; update failure deletes entry.
	q := newListQueue()
	m.SetQueueRepository(q)
	q.entries["d"] = &QueueEntry{JobID: "d", RetryCount: 2}
	eng.startFunc = nil
	_ = repo.Update(ctx, &Job{ID: "d", Type: TypeDownload, Engine: "aria2", Status: StatusFailed})
	j, err = m.Retry(ctx, "d")
	if err != nil || j.Status != StatusDownloading || len(q.entries) != 0 {
		t.Fatalf("retry with queue must dispatch via fallback: %+v %v", j, err)
	}
	q.enqueueErr = errors.New("db")
	_ = repo.Update(ctx, &Job{ID: "d", Type: TypeDownload, Engine: "aria2", Status: StatusFailed})
	_, err = m.Retry(ctx, "d")
	requireAppCode(t, err, ErrInternalError)
	q.enqueueErr = nil
	repo.updateErr = errors.New("db")
	if _, err := m.Retry(ctx, "d"); err == nil || len(q.entries) != 0 {
		t.Fatalf("update failure must remove the queue entry: %v", err)
	}
}

func TestCov_ScheduleRetry(t *testing.T) {
	ctx := context.Background()
	m, _, _, cleanup, _ := setupManagerTest(t)
	defer cleanup()
	repo := m.repo.(*fakeJobRepository)
	q := newListQueue()
	m.SetQueueRepository(q)
	exec := newCovExecRepo()
	m.SetExecutionRepository(exec)
	_, err := m.ScheduleRetry(ctx, "missing", time.Minute)
	requireAppCode(t, err, ErrJobNotFound)
	_ = repo.Create(ctx, &Job{ID: "dl", Status: StatusDownloading})
	_, err = m.ScheduleRetry(ctx, "dl", time.Minute)
	requireAppCode(t, err, ErrInvalidJobState)

	_ = repo.Create(ctx, &Job{ID: "f", Status: StatusFailed, EngineID: "g"})
	j, err := m.ScheduleRetry(ctx, "f", time.Minute)
	if err != nil || j.Status != StatusQueued {
		t.Fatalf("schedule retry failed: %v", err)
	}
	e := q.entries["f"]
	if e == nil || e.Action != QueueActionResume || e.NotBefore == nil || e.RetryCount != 1 {
		t.Fatalf("unexpected queue entry %+v", e)
	}
	if _, err := m.ScheduleRetry(ctx, "f", time.Minute); err != nil {
		t.Fatalf("second retry (from QUEUED) failed: %v", err)
	}
	if got := q.entries["f"].RetryCount; got != 2 {
		t.Fatalf("retry count must advance from the previous queue entry, got %d", got)
	}
	q.enqueueErr = errors.New("db")
	_, err = m.ScheduleRetry(ctx, "f", time.Minute)
	requireAppCode(t, err, ErrInternalError)
	q.enqueueErr = nil
	repo.updateErr = errors.New("db")
	if _, err := m.ScheduleRetry(ctx, "f", time.Minute); err == nil {
		t.Fatal("update failure must surface")
	}
}

func TestCov_GetTorrentFiles(t *testing.T) {
	ctx := context.Background()
	m, _, _, cleanup, _ := setupManagerTest(t)
	defer cleanup()
	repo := m.repo.(*fakeJobRepository)
	_ = repo.Create(ctx, &Job{ID: "d", Type: TypeDownload})
	_ = repo.Create(ctx, &Job{ID: "nometa", Type: TypeTorrent})
	_ = repo.Create(ctx, &Job{ID: "t", Type: TypeTorrent, EngineID: "h"})
	_, err := m.GetTorrentFiles(ctx, "missing")
	requireAppCode(t, err, ErrJobNotFound)
	_, err = m.GetTorrentFiles(ctx, "d")
	requireAppCode(t, err, ErrInvalidJobState)
	_, err = m.GetTorrentFiles(ctx, "nometa")
	requireAppCode(t, err, ErrInvalidJobState)
	files, err := m.GetTorrentFiles(ctx, "t")
	if err != nil || len(files) != 1 || files[0].Path != "file1.bin" {
		t.Fatalf("files: %v %v", files, err)
	}
	reg := m.engines.(*fakeEngineRegistry)
	reg.engines["qbittorrent"] = &fakeEngine{}
	_, err = m.GetTorrentFiles(ctx, "t")
	requireAppCode(t, err, ErrEngineError)
	delete(reg.engines, "qbittorrent")
	_, err = m.GetTorrentFiles(ctx, "t")
	requireAppCode(t, err, ErrEngineError)
}

func TestCov_QueueSnapshotReorderPriorityRunNow(t *testing.T) {
	ctx := context.Background()
	m, _, _, cleanup, _ := setupManagerTest(t)
	defer cleanup()
	repo := m.repo.(*fakeJobRepository)

	// Without a queue repo.
	snap, err := m.GetQueueSnapshot(ctx)
	if err != nil || snap.MaxConcurrentDownloads != 3 || len(snap.Items) != 0 {
		t.Fatalf("empty snapshot: %+v %v", snap, err)
	}
	if err := m.ReorderQueue(ctx, JobPriorityNormal, nil); err != nil {
		t.Fatal("reorder without queue is a no-op")
	}
	if err := m.ReorderQueue(ctx, "bogus", nil); err == nil {
		t.Fatal("invalid priority must fail")
	}
	_ = repo.Create(ctx, &Job{ID: "p0", Status: StatusPaused})
	if j, err := m.RunNow(ctx, "p0"); err != nil || j.Status != StatusPaused {
		t.Fatalf("run-now without queue returns the job unchanged: %v", err)
	}

	q := newListQueue()
	m.SetQueueRepository(q)
	sched := NewScheduler(repo, q, func(context.Context) int { return 1 }, nil)
	m.SetScheduler(sched)
	m.SetSettingsService(newSettingsSvc(t, 0))
	for _, j := range []*Job{
		{ID: "a", Engine: "aria2", Status: StatusQueued, Priority: JobPriorityNormal},
		{ID: "b", Engine: "qbittorrent", Status: StatusQueued, Priority: JobPriorityNormal},
		{ID: "c", Engine: "aria2", Status: StatusPaused, Priority: JobPriorityNormal, EngineID: "g"},
		{ID: "d", Engine: "aria2", Status: StatusDownloading, Priority: JobPriorityNormal},
	} {
		_ = repo.Create(ctx, j)
		q.entries[j.ID] = &QueueEntry{JobID: j.ID, Position: 1, Action: QueueActionStart}
	}
	q.entries["ghost"] = &QueueEntry{JobID: "ghost"}
	sched.holdEngine("qbittorrent", errors.New("down"))
	snap, err = m.GetQueueSnapshot(ctx)
	if err != nil {
		t.Fatal(err)
	}
	reasons := map[string]string{}
	for _, it := range snap.Items {
		reasons[it.JobID] = it.WaitingReason
	}
	if snap.QueuedDownloads != 2 || snap.PausedDownloads != 1 || snap.RunningDownloads != 1 ||
		reasons["a"] != "waiting_for_slot" || reasons["b"] != "waiting_for_engine" || reasons["c"] != "paused_by_user" {
		t.Fatalf("unexpected snapshot %+v reasons=%v", snap, reasons)
	}
	q.listErr = errors.New("db")
	if _, err := m.GetQueueSnapshot(ctx); err == nil {
		t.Fatal("list error must surface")
	}
	if err := m.ReorderQueue(ctx, JobPriorityNormal, []string{"a"}); err == nil {
		t.Fatal("list error must surface in reorder")
	}
	q.listErr = nil
	m.repo = &covRepo{fakeJobRepository: repo, countErr: errors.New("db")}
	if _, err := m.GetQueueSnapshot(ctx); err == nil {
		t.Fatal("count error must surface")
	}
	m.repo = repo

	// Reorder validation.
	requireAppCode(t, m.ReorderQueue(ctx, JobPriorityNormal, []string{"a"}), ErrInvalidRequest)
	requireAppCode(t, m.ReorderQueue(ctx, JobPriorityNormal, []string{"a", "a", "b"}), ErrInvalidRequest)
	requireAppCode(t, m.ReorderQueue(ctx, JobPriorityNormal, []string{"a", "b", "d"}), ErrInvalidRequest)
	q.reorderErr = errors.New("db")
	if err := m.ReorderQueue(ctx, JobPriorityNormal, []string{"c", "b", "a"}); err == nil {
		t.Fatal("reorder error must surface")
	}
	q.reorderErr = nil
	if err := m.ReorderQueue(ctx, JobPriorityNormal, []string{"c", "b", "a"}); err != nil || strings.Join(q.reordered, ",") != "c,b,a" {
		t.Fatalf("reorder failed: %v %v", err, q.reordered)
	}
	if err := m.ReorderQueue(ctx, JobPriorityHigh, nil); err != nil {
		t.Fatalf("empty lane reorder: %v", err)
	}

	// SetJobPriority.
	_, err = m.SetJobPriority(ctx, "a", "bogus")
	requireAppCode(t, err, ErrInvalidPriority)
	_, err = m.SetJobPriority(ctx, "missing", JobPriorityHigh)
	requireAppCode(t, err, ErrJobNotFound)
	if j, err := m.SetJobPriority(ctx, "a", JobPriorityNormal); err != nil || j.Priority != JobPriorityNormal {
		t.Fatal("same priority is a no-op")
	}
	q.nextPosErr = errors.New("db")
	_, err = m.SetJobPriority(ctx, "a", JobPriorityHigh)
	requireAppCode(t, err, ErrInternalError)
	q.nextPosErr = nil
	delete(q.entries, "d")
	if j, err := m.SetJobPriority(ctx, "d", JobPriorityLow); err != nil || j.Priority != JobPriorityLow {
		t.Fatalf("running job priority update failed: %v", err)
	}
	repo.updateErr = errors.New("db")
	if _, err := m.SetJobPriority(ctx, "d", JobPriorityHigh); err == nil {
		t.Fatal("update failure must surface")
	}
	repo.updateErr = nil

	// RunNow.
	_ = repo.Create(ctx, &Job{ID: "seed", Status: StatusSeeding})
	_ = repo.Create(ctx, &Job{ID: "done", Status: StatusCompleted})
	_ = repo.Create(ctx, &Job{ID: "fail", Status: StatusFailed})
	_ = repo.Create(ctx, &Job{ID: "sel", Status: StatusAwaitingSelection})
	for _, id := range []string{"seed", "done", "fail", "sel"} {
		_, err := m.RunNow(ctx, id)
		requireAppCode(t, err, ErrInvalidJobState)
	}
	_, err = m.RunNow(ctx, "missing")
	requireAppCode(t, err, ErrJobNotFound)
	q.getErr = errors.New("db")
	_, err = m.RunNow(ctx, "a")
	requireAppCode(t, err, ErrInternalError)
	q.getErr = nil
	delete(q.entries, "c")
	j, err := m.RunNow(ctx, "c")
	if err != nil || j.Status != StatusQueued || q.entries["c"].Action != QueueActionResume || q.entries["c"].Position != RunNowPositionSentinel {
		t.Fatalf("paused run-now must enqueue a resume at the head: %+v %v", q.entries["c"], err)
	}
	_ = repo.Update(ctx, &Job{ID: "c", Status: StatusPaused, EngineID: "g"})
	q.enqueueErr = errors.New("db")
	_, err = m.RunNow(ctx, "c")
	requireAppCode(t, err, ErrInternalError)
	q.enqueueErr = nil
	repo.updateErr = errors.New("db")
	_, err = m.RunNow(ctx, "c")
	requireAppCode(t, err, ErrInternalError)
}

func TestCov_SyncSnapshotErrors(t *testing.T) {
	ctx := context.Background()
	m, _, _, cleanup, _ := setupManagerTest(t)
	defer cleanup()
	snap, err := m.GetSyncSnapshot(ctx)
	if err != nil || snap.Jobs == nil || len(snap.Jobs) != 0 {
		t.Fatalf("empty snapshot must have a non-nil job list: %+v %v", snap, err)
	}
	q := newListQueue()
	m.SetQueueRepository(q)
	q.listErr = errors.New("db")
	if _, err := m.GetSyncSnapshot(ctx); err == nil {
		t.Fatal("queue error must surface")
	}
}
