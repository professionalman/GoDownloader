package job

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"downloader/internal/storage"
)

// covExecRepo is an in-memory finalization journal + cursor store; other methods are unused here.
type covExecRepo struct {
	IExecutionRepository
	mu         sync.Mutex
	records    map[string]*FinalizationRecord
	phases     map[string][]FinalizationPhase
	pending    []FinalizationRecord
	pendingErr error
	cursor     int64
	cursorErr  error
	phaseErr   error
}

func newCovExecRepo() *covExecRepo {
	return &covExecRepo{records: map[string]*FinalizationRecord{}, phases: map[string][]FinalizationPhase{}}
}

func (r *covExecRepo) SaveFinalizationRecord(_ context.Context, rec *FinalizationRecord) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	cp := *rec
	r.records[rec.ID] = &cp
	return nil
}
func (r *covExecRepo) UpdateFinalizationPhase(_ context.Context, id string, phase FinalizationPhase, _ string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.phaseErr != nil && phase == FinalizationPhaseComplete {
		return r.phaseErr
	}
	r.phases[id] = append(r.phases[id], phase)
	return nil
}
func (r *covExecRepo) lastPhase(id string) FinalizationPhase {
	r.mu.Lock()
	defer r.mu.Unlock()
	p := r.phases[id]
	if len(p) == 0 {
		return ""
	}
	return p[len(p)-1]
}
func (r *covExecRepo) GetPendingFinalizations(context.Context) ([]FinalizationRecord, error) {
	return r.pending, r.pendingErr
}
func (r *covExecRepo) GetLatestExecution(context.Context, string) (*JobExecution, error) {
	return &JobExecution{ID: "exec-1"}, nil
}
func (r *covExecRepo) GetEventCursor(context.Context, string) (int64, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.cursor, r.cursorErr
}
func (r *covExecRepo) AdvanceEventCursor(context.Context, string) (int64, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.cursorErr != nil {
		return 0, r.cursorErr
	}
	r.cursor++
	return r.cursor, nil
}

// covStorage is a configurable storage service double backed by the real storage helpers.
type covStorage struct {
	regressionMockStorage
	resolveErr  error
	finalizeErr error
	cleanupErr  error
	prepared    []string
	cleaned     []string
}

func (s *covStorage) ResolveFinalPath(src, dest string, p storage.FilenameConflictPolicy) (string, error) {
	if s.resolveErr != nil {
		return "", s.resolveErr
	}
	return storage.ResolveFinalPath(src, dest, p)
}
func (s *covStorage) FinalizeFileToPath(_ context.Context, src, dst string, overwrite bool) error {
	if s.finalizeErr != nil {
		return s.finalizeErr
	}
	return storage.MoveOrCopyFileExact(src, dst, overwrite)
}
func (s *covStorage) PrepareWorkDir(_ context.Context, jobID, _ string) error {
	s.prepared = append(s.prepared, jobID)
	return errors.New("prepare failed")
}
func (s *covStorage) CleanupWorkDir(_ context.Context, jobID, _ string) error {
	s.cleaned = append(s.cleaned, jobID)
	return s.cleanupErr
}

func writeFile(t *testing.T, path, content string) string {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

func sha(content string) string {
	s := sha256.Sum256([]byte(content))
	return hex.EncodeToString(s[:])
}

func TestCov_ValidateArtifactFileAndHelpers(t *testing.T) {
	dir := t.TempDir()
	f := writeFile(t, filepath.Join(dir, "a.bin"), "hello")
	empty := writeFile(t, filepath.Join(dir, "empty.bin"), "")
	cases := []struct {
		name   string
		path   string
		size   int64
		digest string
		want   bool
	}{
		{"empty path", "", 0, "", false},
		{"missing", filepath.Join(dir, "nope"), 0, "", false},
		{"dir", dir, 0, "", false},
		{"size mismatch", f, 3, "", false},
		{"empty file no size", empty, 0, "", false},
		{"ok size", f, 5, "", true},
		{"ok digest prefixed", f, 0, "SHA256:" + strings.ToUpper(sha("hello")), true},
		{"bad digest", f, 5, sha("other"), false},
	}
	for _, c := range cases {
		if got := validateArtifactFile(c.path, c.size, c.digest, false); got != c.want {
			t.Errorf("%s: got %v want %v", c.name, got, c.want)
		}
	}
	if fileExists("") || fileExists(dir) || !fileExists(f) {
		t.Fatal("fileExists mismatch")
	}

	// findRenamedArtifact requires a digest and strips an existing " (n)" suffix.
	if _, ok := findRenamedArtifact(dir, filepath.Join(dir, "movie.mkv"), 5, ""); ok {
		t.Fatal("no digest: never adopt")
	}
	renamed := writeFile(t, filepath.Join(dir, "movie (2).mkv"), "hello")
	if got, ok := findRenamedArtifact(dir, filepath.Join(dir, "movie (1).mkv"), 5, sha("hello")); !ok || got != renamed {
		t.Fatalf("expected %s, got %s %v", renamed, got, ok)
	}
	if _, ok := findRenamedArtifact(dir, filepath.Join(dir, "movie (x).mkv"), 5, sha("hello")); ok {
		t.Fatal("non-numeric suffix must not be stripped")
	}
	if _, ok := findRenamedArtifact(dir, filepath.Join(dir, "movie.mkv"), 5, sha("nope")); ok {
		t.Fatal("digest mismatch must not adopt")
	}
}

func TestCov_StagedOutputFile(t *testing.T) {
	work := t.TempDir()
	f := writeFile(t, filepath.Join(work, "out.bin"), "abc")
	if _, err := os.Stat(f); err != nil {
		t.Fatal(err)
	}
	if size, err := stagedOutputFile(work, f); err != nil || size != 3 {
		t.Fatalf("got %d %v", size, err)
	}
	sub := filepath.Join(work, "sub")
	_ = os.Mkdir(sub, 0o755)
	for name, path := range map[string]string{
		"empty":   "",
		"same":    work,
		"outside": filepath.Join(filepath.Dir(work), "x.bin"),
		"missing": filepath.Join(work, "missing.bin"),
		"dir":     sub,
	} {
		if _, err := stagedOutputFile(work, path); err == nil {
			t.Errorf("%s: expected error", name)
		}
	}
}

func TestCov_RemoveWorkDirFilesKeepingMarker(t *testing.T) {
	if err := removeWorkDirFilesKeepingMarker("j", filepath.Join(t.TempDir(), "absent")); err != nil {
		t.Fatalf("missing dir is a no-op: %v", err)
	}
	unmarked := t.TempDir()
	writeFile(t, filepath.Join(unmarked, "f"), "x")
	if err := removeWorkDirFilesKeepingMarker("j", unmarked); err == nil {
		t.Fatal("unmarked dir must fail closed")
	}
	if !fileExists(filepath.Join(unmarked, "f")) {
		t.Fatal("unmarked files must be kept")
	}
	marked := t.TempDir()
	if err := storage.WriteWorkDirMarker(marked, "j"); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(marked, "f"), "x")
	writeFile(t, filepath.Join(marked, "d", "g"), "y")
	if err := removeWorkDirFilesKeepingMarker("j", marked); err != nil {
		t.Fatal(err)
	}
	entries, _ := os.ReadDir(marked)
	if len(entries) != 1 || entries[0].Name() != storage.WorkDirMarkerFilename {
		t.Fatalf("only the marker must remain: %v", entries)
	}
}

func TestCov_CleanupStagedDirectWorkDirAndFallbackExecDir(t *testing.T) {
	m, _, _, cleanup, _ := setupManagerTest(t)
	defer cleanup()
	ctx := context.Background()
	st := &covStorage{}
	m.SetStorageService(st)
	work := t.TempDir()
	_ = storage.WriteWorkDirMarker(work, "s")
	j := &Job{ID: "s", Type: TypeDownload, WorkDir: work}
	m.cleanupStagedDirectWorkDir(ctx, j)
	if len(st.cleaned) != 1 {
		t.Fatalf("cleanup must be delegated once, got %v", st.cleaned)
	}
	// Not staged: no-op.
	m.cleanupStagedDirectWorkDir(ctx, &Job{ID: "x", Type: TypeTorrent, WorkDir: work})
	// Cancelled context ends the retry loop after the first failure.
	st.cleanupErr = errors.New("locked")
	cctx, cancel := context.WithCancel(ctx)
	cancel()
	m.cleanupStagedDirectWorkDir(cctx, j)
	if len(st.cleaned) != 2 {
		t.Fatalf("expected a single attempt under a cancelled context, got %v", st.cleaned)
	}

	if dir := m.fallbackExecDir(ctx, j); dir != work || len(st.prepared) != 1 {
		t.Fatalf("staged job must use and prepare its work dir: %s %v", dir, st.prepared)
	}
	if dir := m.fallbackExecDir(ctx, &Job{ID: "t", Type: TypeTorrent}); dir != m.downloadDir {
		t.Fatalf("torrent job must use the download dir, got %s", dir)
	}
}

func TestCov_FailJobWithReason(t *testing.T) {
	ctx := context.Background()
	m, _, bus, cleanup, _ := setupManagerTest(t)
	defer cleanup()
	repo := m.repo.(*fakeJobRepository)
	_ = repo.Create(ctx, &Job{ID: "a", Status: StatusDownloading})
	repo.updateErr = errors.New("db")
	m.failJobWithReason(ctx, &Job{ID: "a", Status: StatusDownloading}, "x")
	if countEvents(bus, EventJobFailed, "a") != 0 {
		t.Fatal("no event on persist failure")
	}
	repo.updateErr = nil
	_ = repo.Update(ctx, &Job{ID: "a", Status: StatusPaused})
	m.failJobWithReason(ctx, &Job{ID: "a", Status: StatusDownloading}, "x")
	if got, _ := repo.GetByID(ctx, "a"); got.Status != StatusPaused || countEvents(bus, EventJobFailed, "a") != 0 {
		t.Fatal("lost race must not persist FAILED")
	}
	sched := NewScheduler(repo, &fakeQueueRepo{}, func(context.Context) int { return 1 }, nil)
	m.SetScheduler(sched)
	m.failJobWithReason(ctx, &Job{ID: "a", Status: StatusPaused}, "boom")
	if got, _ := repo.GetByID(ctx, "a"); got.Status != StatusFailed || got.Error != "boom" || countEvents(bus, EventJobFailed, "a") != 1 {
		t.Fatalf("expected FAILED, got %+v", got)
	}
	if len(sched.kickCh) != 1 {
		t.Fatal("failure must kick the scheduler")
	}
}

type finEnv struct {
	m     *Manager
	repo  *fakeJobRepository
	exec  *covExecRepo
	bus   *fakeEventBus
	dest  string
	stage string
}

func newFinEnv(t *testing.T) *finEnv {
	t.Helper()
	m, _, bus, cleanup, _ := setupManagerTest(t)
	t.Cleanup(cleanup)
	exec := newCovExecRepo()
	m.SetExecutionRepository(exec)
	return &finEnv{m: m, repo: m.repo.(*fakeJobRepository), exec: exec, bus: bus, dest: t.TempDir(), stage: t.TempDir()}
}

func (e *finEnv) job(t *testing.T, status JobStatus) *Job {
	t.Helper()
	j := &Job{ID: "f", Type: TypeMedia, Status: status, DestinationDir: e.dest, WorkDir: e.stage}
	_ = e.repo.Create(context.Background(), j)
	return j
}

func (e *finEnv) status(id string) JobStatus {
	j, _ := e.repo.GetByID(context.Background(), id)
	return j.Status
}

func TestCov_FinalizeMediaArtifactBranches(t *testing.T) {
	ctx := context.Background()

	t.Run("resolve error fails job", func(t *testing.T) {
		e := newFinEnv(t)
		e.m.SetStorageService(&covStorage{resolveErr: errors.New("bad dest")})
		j := e.job(t, StatusProcessing)
		e.m.finalizeMediaArtifact(ctx, j, writeFile(t, filepath.Join(e.stage, "v.mp4"), "data"), 4)
		if e.status("f") != StatusFailed {
			t.Fatal("expected FAILED")
		}
	})

	t.Run("finalize error journals failure", func(t *testing.T) {
		e := newFinEnv(t)
		e.m.SetStorageService(&covStorage{finalizeErr: errors.New("disk full")})
		j := e.job(t, StatusProcessing)
		e.m.finalizeMediaArtifact(ctx, j, writeFile(t, filepath.Join(e.stage, "v.mp4"), "data"), 4)
		if e.status("f") != StatusFailed {
			t.Fatal("expected FAILED")
		}
		var rec *FinalizationRecord
		for _, r := range e.exec.records {
			rec = r
		}
		if rec == nil || rec.ExecutionID != "exec-1" || e.exec.lastPhase(rec.ID) != FinalizationPhaseFailed {
			t.Fatalf("journal must record failure: %+v", rec)
		}
	})

	t.Run("validation failure", func(t *testing.T) {
		e := newFinEnv(t)
		j := e.job(t, StatusProcessing)
		e.m.finalizeMediaArtifact(ctx, j, writeFile(t, filepath.Join(e.stage, "v.mp4"), "data"), 99)
		if e.status("f") != StatusFailed {
			t.Fatal("size mismatch must fail")
		}
	})

	t.Run("db commit error", func(t *testing.T) {
		e := newFinEnv(t)
		j := e.job(t, StatusProcessing)
		e.repo.updateErr = errors.New("db")
		e.m.finalizeMediaArtifact(ctx, j, writeFile(t, filepath.Join(e.stage, "v.mp4"), "data"), 4)
		for id := range e.exec.records {
			if e.exec.lastPhase(id) != FinalizationPhaseValidated {
				t.Fatal("the record must stay open for the next attempt")
			}
		}
		if !fileExists(filepath.Join(e.dest, "v.mp4")) {
			t.Fatal("artifact stays published")
		}
	})

	t.Run("lost race", func(t *testing.T) {
		e := newFinEnv(t)
		j := e.job(t, StatusProcessing)
		_ = e.repo.Update(ctx, &Job{ID: "f", Status: StatusPaused})
		e.m.finalizeMediaArtifact(ctx, j, writeFile(t, filepath.Join(e.stage, "v.mp4"), "data"), 4)
		if e.status("f") != StatusPaused || countEvents(e.bus, EventJobCompleted, "f") != 0 {
			t.Fatal("concurrent pause must win")
		}
	})

	t.Run("success with cleanup error and complete-phase error", func(t *testing.T) {
		e := newFinEnv(t)
		st := &covStorage{cleanupErr: errors.New("locked")}
		e.m.SetStorageService(st)
		e.exec.phaseErr = errors.New("journal")
		sched := NewScheduler(e.repo, &fakeQueueRepo{}, func(context.Context) int { return 1 }, nil)
		e.m.SetScheduler(sched)
		j := e.job(t, StatusProcessing)
		e.m.finalizeMediaArtifact(ctx, j, writeFile(t, filepath.Join(e.stage, "v.mp4"), "data"), 4)
		got, _ := e.repo.GetByID(ctx, "f")
		if got.Status != StatusCompleted || got.FinalPath != filepath.Join(e.dest, "v.mp4") || got.TotalBytes != 4 {
			t.Fatalf("expected COMPLETED, got %+v", got)
		}
		if countEvents(e.bus, EventJobCompleted, "f") != 1 || len(st.cleaned) != 1 || len(sched.kickCh) != 1 {
			t.Fatal("completion must publish, clean up and kick")
		}
	})
}

func TestCov_ReconcileFinalizationRecordMatrix(t *testing.T) {
	ctx := context.Background()
	type setup struct {
		phase      FinalizationPhase
		src, dst   bool   // create staging / destination files
		dstContent string // destination content when created
		digest     bool
		policy     string
		renamed    bool
	}
	cases := []struct {
		name       string
		s          setup
		jobStatus  JobStatus
		wantStatus JobStatus
		wantPhase  FinalizationPhase
	}{
		{"prepared src", setup{phase: FinalizationPhasePrepared, src: true}, StatusProcessing, StatusCompleted, FinalizationPhaseComplete},
		{"prepared dst valid digest", setup{phase: FinalizationPhasePrepared, dst: true, dstContent: "payload", digest: true}, StatusProcessing, StatusCompleted, FinalizationPhaseComplete},
		{"prepared nothing", setup{phase: FinalizationPhasePrepared}, StatusProcessing, StatusFailed, FinalizationPhaseFailed},
		{"in_progress src", setup{phase: FinalizationPhaseInProgress, src: true}, StatusProcessing, StatusCompleted, FinalizationPhaseComplete},
		{"in_progress dst valid", setup{phase: FinalizationPhaseInProgress, dst: true, dstContent: "payload"}, StatusProcessing, StatusCompleted, FinalizationPhaseComplete},
		{"in_progress renamed", setup{phase: FinalizationPhaseInProgress, renamed: true, digest: true, policy: "rename"}, StatusProcessing, StatusCompleted, FinalizationPhaseComplete},
		{"in_progress rename dst invalid", setup{phase: FinalizationPhaseInProgress, dst: true, dstContent: "x", policy: "rename"}, StatusProcessing, StatusFailed, FinalizationPhaseFailed},
		{"in_progress rename missing", setup{phase: FinalizationPhaseInProgress, policy: "rename"}, StatusProcessing, StatusFailed, FinalizationPhaseFailed},
		{"in_progress overwrite dst invalid", setup{phase: FinalizationPhaseInProgress, dst: true, dstContent: "x", policy: "overwrite"}, StatusProcessing, StatusFailed, FinalizationPhaseFailed},
		{"in_progress overwrite missing", setup{phase: FinalizationPhaseInProgress, policy: "overwrite"}, StatusProcessing, StatusFailed, FinalizationPhaseFailed},
		{"validated dst valid", setup{phase: FinalizationPhaseValidated, dst: true, dstContent: "payload"}, StatusProcessing, StatusCompleted, FinalizationPhaseComplete},
		{"validated src", setup{phase: FinalizationPhaseValidated, src: true}, StatusProcessing, StatusCompleted, FinalizationPhaseComplete},
		{"validated nothing", setup{phase: FinalizationPhaseValidated}, StatusProcessing, StatusFailed, FinalizationPhaseFailed},
		{"db committed", setup{phase: FinalizationPhaseDBCommitted, dst: true, dstContent: "payload"}, StatusProcessing, StatusCompleted, FinalizationPhaseComplete},
		{"cleanup pending", setup{phase: FinalizationPhaseCleanupPending}, StatusCompleted, StatusCompleted, FinalizationPhaseComplete},
	}
	for _, c := range cases {
		c := c
		t.Run(c.name, func(t *testing.T) {
			e := newFinEnv(t)
			e.job(t, c.jobStatus)
			rec := &FinalizationRecord{
				ID: "rec", JobID: "f", Phase: c.s.phase, ExpectedSize: int64(len("payload")),
				StagingPath: filepath.Join(e.stage, "v.mp4"), DestinationPath: filepath.Join(e.dest, "v.mp4"),
				ConflictPolicy: c.s.policy,
			}
			if c.s.policy == "" {
				rec.ConflictPolicy = "overwrite"
			}
			if c.s.digest {
				rec.ExpectedDigest = sha("payload")
			}
			if c.s.src {
				writeFile(t, rec.StagingPath, "payload")
			}
			if c.s.dst {
				writeFile(t, rec.DestinationPath, c.s.dstContent)
			}
			if c.s.renamed {
				writeFile(t, filepath.Join(e.dest, "v (1).mp4"), "payload")
			}
			var summary RecoverySummary
			e.m.reconcileFinalizationRecord(ctx, rec, &summary)
			if got := e.status("f"); got != c.wantStatus {
				j, _ := e.repo.GetByID(ctx, "f")
				t.Fatalf("status %s want %s (err=%q)", got, c.wantStatus, j.Error)
			}
			if got := e.exec.lastPhase("rec"); got != c.wantPhase {
				t.Fatalf("phase %s want %s", got, c.wantPhase)
			}
			if c.wantPhase == FinalizationPhaseComplete && summary.ReconciledFinalizations != 1 {
				t.Fatalf("summary not counted: %+v", summary)
			}
			if c.wantPhase == FinalizationPhaseFailed && len(summary.Issues) != 1 {
				t.Fatalf("summary issue missing: %+v", summary)
			}
			if c.s.renamed {
				j, _ := e.repo.GetByID(ctx, "f")
				if j.FinalPath != filepath.Join(e.dest, "v (1).mp4") {
					t.Fatalf("renamed artifact must be adopted, got %s", j.FinalPath)
				}
			}
		})
	}
}

func TestCov_ReconcileFinalizationJournalAndEdges(t *testing.T) {
	ctx := context.Background()
	e := newFinEnv(t)
	// Terminal phases are ignored.
	e.m.reconcileFinalizationRecord(ctx, &FinalizationRecord{ID: "done", Phase: FinalizationPhaseComplete}, nil)
	if e.exec.lastPhase("done") != "" {
		t.Fatal("complete record must be ignored")
	}
	// Missing job fails the record.
	var summary RecoverySummary
	e.m.reconcileFinalizationRecord(ctx, &FinalizationRecord{ID: "orphan", JobID: "ghost", Phase: FinalizationPhasePrepared}, &summary)
	if e.exec.lastPhase("orphan") != FinalizationPhaseFailed || len(summary.Issues) != 1 {
		t.Fatal("orphan record must fail")
	}

	// Journal query error / empty / non-empty.
	e.exec.pendingErr = errors.New("db")
	e.m.reconcileFinalizationJournal(ctx, &summary)
	e.exec.pendingErr = nil
	e.m.reconcileFinalizationJournal(ctx, &summary)
	e.job(t, StatusCompleted)
	e.exec.pending = []FinalizationRecord{{ID: "p1", JobID: "f", Phase: FinalizationPhaseCleanupPending}}
	e.m.reconcileFinalizationJournal(ctx, &summary)
	if e.exec.lastPhase("p1") != FinalizationPhaseComplete {
		t.Fatal("pending record must be reconciled")
	}
	var nilExec Manager
	nilExec.reconcileFinalizationJournal(ctx, nil) // no exec repo: no-op

	// executeCleanupAndComplete edge cases.
	if err := e.m.executeCleanupAndComplete(ctx, &Job{}, nil, nil); err != nil {
		t.Fatal(err)
	}
	e.exec.phaseErr = errors.New("journal")
	if err := e.m.executeCleanupAndComplete(ctx, &Job{ID: "f"}, &FinalizationRecord{ID: "x"}, nil); err == nil {
		t.Fatal("phase error must surface")
	}
}

func TestCov_ResumeFinalizationFromSourceFailures(t *testing.T) {
	ctx := context.Background()
	mk := func(t *testing.T, st *covStorage) (*finEnv, *FinalizationRecord) {
		e := newFinEnv(t)
		if st != nil {
			e.m.SetStorageService(st)
		}
		e.job(t, StatusProcessing)
		rec := &FinalizationRecord{ID: "rec", JobID: "f", StagingPath: writeFile(t, filepath.Join(e.stage, "v.mp4"), "payload"),
			DestinationPath: filepath.Join(e.dest, "other.mp4"), ExpectedSize: 7, ConflictPolicy: "rename"}
		return e, rec
	}
	j := func(e *finEnv) *Job { x, _ := e.repo.GetByID(ctx, "f"); return x }

	e, rec := mk(t, &covStorage{resolveErr: errors.New("bad")})
	var s RecoverySummary
	e.m.resumeFinalizationFromSource(ctx, j(e), rec, &s)
	if e.status("f") != StatusFailed || len(s.Issues) != 1 {
		t.Fatal("resolve error must fail")
	}

	e, rec = mk(t, &covStorage{finalizeErr: errors.New("io")})
	s = RecoverySummary{}
	e.m.resumeFinalizationFromSource(ctx, j(e), rec, &s)
	if e.status("f") != StatusFailed || len(s.Issues) != 1 {
		t.Fatal("move error must fail")
	}
	if rec.DestinationPath != filepath.Join(e.dest, "v.mp4") || e.exec.records["rec"] == nil {
		t.Fatal("re-resolved destination must be journaled")
	}

	e, rec = mk(t, &covStorage{})
	rec.ExpectedSize = 99
	s = RecoverySummary{}
	e.m.resumeFinalizationFromSource(ctx, j(e), rec, &s)
	if e.status("f") != StatusFailed || len(s.Issues) != 1 {
		t.Fatal("validation error must fail")
	}

	// commitAndCleanupFinalization with unknown size uses the file size; after a DB error the record stays open.
	e, rec = mk(t, nil)
	writeFile(t, rec.DestinationPath, "12345")
	rec.ExpectedSize = 0
	rec.StagingPath = ""
	jj := j(e)
	e.m.commitAndCleanupFinalization(ctx, jj, rec, nil)
	if got := j(e); got.Status != StatusCompleted || got.TotalBytes != 5 {
		t.Fatalf("expected completed with stat size, got %+v", got)
	}
	e.repo.updateErr = errors.New("db")
	s = RecoverySummary{}
	e.m.commitAndCleanupFinalization(ctx, jj, &FinalizationRecord{ID: "r2", DestinationPath: rec.DestinationPath}, &s)
	if e.exec.lastPhase("r2") != "" || len(s.Issues) != 1 {
		t.Fatal("the record must stay open for the next start")
	}
}

// The user cancels a video at the moment in which recovery wants to queue it again.
func TestCancelledVideoIsNotQueuedByRecovery(t *testing.T) {
	ctx := context.Background()
	mgr, repo, _, storageSvc, _, dataDir := setupStorageTestEnv(t)
	mgr.SetExecutionRepository(newCovExecRepo())
	j := &Job{ID: "v", Type: TypeMedia, Engine: "ytdlp", Status: StatusCancelled, WorkDir: filepath.Join(dataDir, "tmp", "v"), MediaInfo: &MediaInfo{SelectedFmt: "137"}}
	if err := errors.Join(repo.Create(ctx, j), storageSvc.PrepareWorkDir(ctx, j.ID, j.WorkDir)); err != nil {
		t.Fatal(err)
	}
	old := *j
	old.Status = StatusDownloading
	summary := RecoverySummary{}
	mgr.recoverJob(ctx, &old, &summary)
	if stored, _ := repo.GetByID(ctx, j.ID); stored.Status != StatusCancelled || summary.RequeuedMediaJobs != 0 || summary.InterruptedMediaJobs != 0 {
		t.Fatalf("%s, %+v", stored.Status, summary)
	}
}
