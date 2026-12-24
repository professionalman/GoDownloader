package job

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"math/rand"
	"net/http"
	"net/http/httptest"
	"os"
	"path"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"downloader/internal/networkpolicy"
	"downloader/internal/storage"
)

// D-6 regression suite: cross-Job download artifact isolation for direct (aria2) downloads.
//
// aria2Model reproduces the aria2 1.37.0 behaviour observed in the V0.9.1 OBS-2 Sandbox reproduction (offline,
// installed b37a43d candidate, Cases A-D) at the boundary GoDownloader controls - the directory passed to Start:
//   - the output name is the URL basename inside that directory;
//   - an existing "<name>" with "<name>.aria2" is RESUMED with a Range request from the control file's offset,
//     whoever created it (Case A/D: equal length -> silent splice; Case C: legitimate same-Job resume);
//   - a control file whose total length differs from the remote length aborts ("total length mismatch", Case B);
//   - an existing "<name>" without a control file is auto-renamed to "<name>.N.<ext>", and the rename loop also
//     accepts a candidate that has a control file (Stage A OBS-2 landed in q1.3.bin);
//   - cancellation (aria2.forceRemove) leaves the partial file and the control file in place.
//
// The real-daemon behaviour itself is evidenced by the Sandbox logs; this model lets the invariant be tested
// deterministically without running a third-party daemon on the host.
type aria2Model struct {
	mu      sync.Mutex
	seq     int
	budget  map[string]int64 // bytes to transfer for the next Start of a Job ID (0 = to completion)
	tasks   map[string]*aria2ModelTask
	started []string // "jobID|dir"
}

type aria2ModelTask struct {
	path  string
	total int64
	done  int64
	err   string
	from  int64 // offset this attempt resumed from
}

type aria2Control struct {
	Total int64 `json:"total"`
	Done  int64 `json:"done"`
}

func newAria2Model() *aria2Model {
	return &aria2Model{budget: map[string]int64{}, tasks: map[string]*aria2ModelTask{}}
}

func fileExistsT(p string) bool { _, err := os.Stat(p); return err == nil }

func (a *aria2Model) Capabilities() networkpolicy.EngineCapabilities {
	return (&fakeEngine{}).Capabilities()
}

func (a *aria2Model) outputPath(dir, name string) string {
	candidate := filepath.Join(dir, name)
	ext := filepath.Ext(name)
	base := strings.TrimSuffix(name, ext)
	for i := 1; ; i++ {
		if !fileExistsT(candidate) || fileExistsT(candidate+".aria2") {
			return candidate
		}
		candidate = filepath.Join(dir, fmt.Sprintf("%s.%d%s", base, i, ext))
	}
}

func (a *aria2Model) Start(ctx context.Context, j *Job, dir string) (string, error) {
	a.mu.Lock()
	a.seq++
	gid := fmt.Sprintf("gid-%03d", a.seq)
	budget := a.budget[j.ID]
	delete(a.budget, j.ID)
	a.started = append(a.started, j.ID+"|"+dir)
	a.mu.Unlock()

	u := j.Source
	out := a.outputPath(dir, path.Base(strings.TrimSuffix(u, "/")))
	head, err := http.Head(u)
	if err != nil {
		return "", err
	}
	head.Body.Close()
	total := head.ContentLength
	task := &aria2ModelTask{path: out, total: total}

	var offset int64
	if fileExistsT(out) && fileExistsT(out+".aria2") {
		raw, _ := os.ReadFile(out + ".aria2")
		var ctl aria2Control
		_ = json.Unmarshal(raw, &ctl)
		if ctl.Total != total {
			task.err = fmt.Sprintf("total length mismatch. expected: %d, actual: %d", total, ctl.Total)
			a.mu.Lock()
			a.tasks[gid] = task
			a.mu.Unlock()
			return gid, nil
		}
		offset = ctl.Done
	}
	task.from = offset

	req, _ := http.NewRequest(http.MethodGet, u, nil)
	if offset > 0 {
		req.Header.Set("Range", fmt.Sprintf("bytes=%d-", offset))
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	f, err := os.OpenFile(out, os.O_RDWR|os.O_CREATE, 0644)
	if err != nil {
		return "", err
	}
	if _, err := f.Seek(offset, io.SeekStart); err != nil {
		f.Close()
		return "", err
	}
	want := total - offset
	if budget > 0 && budget < want {
		want = budget
	}
	n, copyErr := io.CopyN(f, resp.Body, want)
	f.Close()
	if copyErr != nil {
		return "", copyErr
	}
	task.done = offset + n
	if task.done < total {
		ctl, _ := json.Marshal(aria2Control{Total: total, Done: task.done})
		if err := os.WriteFile(out+".aria2", ctl, 0644); err != nil {
			return "", err
		}
	} else {
		_ = os.Remove(out + ".aria2")
	}
	a.mu.Lock()
	a.tasks[gid] = task
	a.mu.Unlock()
	return gid, nil
}

func (a *aria2Model) task(gid string) *aria2ModelTask {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.tasks[gid]
}

func (a *aria2Model) Status(ctx context.Context, j *Job) (*EngineStatus, error) {
	t := a.task(j.EngineID)
	if t == nil {
		return nil, fmt.Errorf("unknown gid %s", j.EngineID)
	}
	st := &EngineStatus{TotalBytes: t.total, CompletedBytes: t.done, OutputPath: t.path, FileName: filepath.Base(t.path)}
	switch {
	case t.err != "":
		st.Status, st.Error = StatusFailed, t.err
	case t.done >= t.total:
		st.Status, st.Progress = StatusCompleted, 100
	default:
		st.Status, st.Progress = StatusDownloading, float64(t.done)*100/float64(t.total)
	}
	return st, nil
}

// Cancel models aria2.forceRemove: the task is dropped, the partial file and control file stay on disk.
func (a *aria2Model) Cancel(ctx context.Context, j *Job) error { return nil }
func (a *aria2Model) Pause(ctx context.Context, j *Job) error  { return nil }
func (a *aria2Model) Resume(ctx context.Context, j *Job) error { return nil }

// ---- environment -------------------------------------------------------------------------------------------------

type d6Env struct {
	mgr         *Manager
	repo        *fakeJobRepository
	queue       *fakeQueueRepo
	storage     *storage.StorageService
	downloadDir string
	dataDir     string
	eng         *aria2Model
	srv         *httptest.Server
	payloads    map[string][]byte
	mu          sync.Mutex
	ranges      []string // "<path> <Range header>"
}

func newD6Env(t *testing.T) *d6Env {
	t.Helper()
	mgr, repo, queue, st, downloadDir, dataDir := setupStorageTestEnv(t)
	e := &d6Env{mgr: mgr, repo: repo, queue: queue, storage: st, downloadDir: downloadDir, dataDir: dataDir,
		eng: newAria2Model(), payloads: map[string][]byte{}}
	mgr.engines.(*fakeEngineRegistry).engines["aria2"] = e.eng
	// An attached but not started scheduler: Retry/Resume enqueue instead of starting through the scheduler-less
	// fallback, so every engine start in this suite goes through the production dispatchQueuedJob.
	mgr.SetScheduler(NewScheduler(repo, queue, func(context.Context) int { return 8 }, func(context.Context, *QueuedJob) error { return nil }))
	e.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		e.mu.Lock()
		body, ok := e.payloads[r.URL.Path]
		if r.Method == http.MethodGet {
			e.ranges = append(e.ranges, r.URL.Path+" "+r.Header.Get("Range"))
		}
		e.mu.Unlock()
		if !ok {
			http.NotFound(w, r)
			return
		}
		http.ServeContent(w, r, path.Base(r.URL.Path), time.Time{}, bytes.NewReader(body))
	}))
	t.Cleanup(e.srv.Close)
	return e
}

// payload registers deterministic content at urlPath and returns its URL.
func (e *d6Env) payload(urlPath string, size int, seed int64) string {
	b := make([]byte, size)
	rand.New(rand.NewSource(seed)).Read(b)
	e.mu.Lock()
	e.payloads[urlPath] = b
	e.mu.Unlock()
	return e.srv.URL + urlPath
}

func (e *d6Env) sha(urlPath string) string {
	e.mu.Lock()
	defer e.mu.Unlock()
	s := sha256.Sum256(e.payloads[urlPath])
	return hex.EncodeToString(s[:])
}

func fileSHA(t *testing.T, p string) (string, int64) {
	t.Helper()
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatalf("read %s: %v", p, err)
	}
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:]), int64(len(b))
}

func (e *d6Env) rangesFor(urlPath string) []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	var out []string
	for _, r := range e.ranges {
		if strings.HasPrefix(r, urlPath+" ") {
			out = append(out, strings.TrimSpace(strings.TrimPrefix(r, urlPath)))
		}
	}
	return out
}

// newDirectJob persists a QUEUED direct Job resolved exactly as CreateWithOptions resolves an aria2 Job.
func (e *d6Env) newDirectJob(t *testing.T, id, url string) *Job {
	t.Helper()
	ctx := context.Background()
	res, err := e.mgr.resolveJobStorage(ctx, "", "", "", id, true)
	if err != nil {
		t.Fatalf("resolve storage: %v", err)
	}
	j := &Job{ID: id, Source: url, Name: path.Base(url), Status: StatusQueued, Type: TypeDownload, Engine: "aria2",
		DestinationDir: res.DestinationDir, WorkDir: res.WorkDir, ConflictPolicy: FilenameConflictPolicy(res.ConflictPolicy),
		CreatedAt: time.Now(), UpdatedAt: time.Now()}
	if err := e.repo.Create(ctx, j); err != nil {
		t.Fatalf("create: %v", err)
	}
	return j
}

func (e *d6Env) dispatch(t *testing.T, id string, budget int64) {
	t.Helper()
	e.eng.mu.Lock()
	e.eng.budget[id] = budget
	e.eng.mu.Unlock()
	_ = e.queue.Enqueue(context.Background(), &QueueEntry{JobID: id, Action: QueueActionStart})
	if err := e.mgr.dispatchQueuedJob(context.Background(), &QueuedJob{JobID: id, Action: QueueActionStart}); err != nil {
		t.Fatalf("dispatch %s: %v", id, err)
	}
}

func (e *d6Env) job(t *testing.T, id string) *Job {
	t.Helper()
	j, err := e.repo.GetByID(context.Background(), id)
	if err != nil || j == nil {
		t.Fatalf("get %s: %v", id, err)
	}
	return j
}

// observe applies the engine's current status for id, as the progress monitor does.
func (e *d6Env) observe(t *testing.T, id string) {
	t.Helper()
	j := e.job(t, id)
	st, err := e.eng.Status(context.Background(), j)
	if err != nil {
		t.Fatalf("status %s: %v", id, err)
	}
	e.mgr.UpdateJobFromEngine(context.Background(), j, st, true)
}

func (e *d6Env) partialBytes(t *testing.T, id string) (string, int64) {
	t.Helper()
	tk := e.eng.task(e.job(t, id).EngineID)
	if tk == nil || tk.done <= 0 || tk.done >= tk.total {
		t.Fatalf("job %s has no genuine partial state: %+v", id, tk)
	}
	if !fileExistsT(tk.path) || !fileExistsT(tk.path+".aria2") {
		t.Fatalf("job %s partial artifacts missing at %s", id, tk.path)
	}
	return tk.path, tk.done
}

func logEvidence(t *testing.T, rows [][2]string) {
	t.Helper()
	for _, r := range rows {
		t.Logf("EVIDENCE | %-24s | %s", r[0], r[1])
	}
}

// ---- D6-T01 / T02: cross-Job collisions ---------------------------------------------------------------------------

func runCrossJobCollision(t *testing.T, sizeA, sizeB int) {
	e := newD6Env(t)
	urlA := e.payload("/a/same.bin", sizeA, 101)
	urlB := e.payload("/b/same.bin", sizeB, 202)

	a := e.newDirectJob(t, "job_d6_aaaa", urlA)
	e.dispatch(t, a.ID, int64(sizeA/3))
	aPartialPath, aPartialBytes := e.partialBytes(t, a.ID)
	if _, err := e.mgr.Cancel(context.Background(), a.ID); err != nil {
		t.Fatalf("cancel A: %v", err)
	}

	b := e.newDirectJob(t, "job_d6_bbbb", urlB)
	e.dispatch(t, b.ID, 0)
	bTask := e.eng.task(e.job(t, b.ID).EngineID)
	e.observe(t, b.ID)

	jb := e.job(t, b.ID)
	if jb.Status != StatusCompleted {
		t.Fatalf("job B status %s (%s)", jb.Status, jb.Error)
	}
	gotSHA, gotSize := fileSHA(t, jb.FinalPath)
	wantSHA := e.sha("/b/same.bin")
	logEvidence(t, [][2]string{
		{"Job A ID", a.ID}, {"Job B ID", b.ID}, {"Requested filename", "same.bin"},
		{"Job A staging path", aPartialPath}, {"Job B staging path", bTask.path},
		{"Job A partial bytes", fmt.Sprint(aPartialBytes)}, {"Expected Job B size", fmt.Sprint(sizeB)},
		{"Actual Job B size", fmt.Sprint(gotSize)}, {"Expected SHA-256", wantSHA}, {"Actual SHA-256", gotSHA},
		{"Final publication path", jb.FinalPath}, {"Job B resumed from", fmt.Sprint(bTask.from)},
		{"Server ranges /b/same.bin", fmt.Sprint(e.rangesFor("/b/same.bin"))},
	})
	if gotSHA != wantSHA || gotSize != int64(sizeB) {
		t.Fatalf("INTEGRITY FAILURE: job B content is not payload B (size %d, sha %s)", gotSize, gotSHA)
	}
	if bTask.from != 0 {
		t.Fatalf("job B resumed from offset %d: it adopted partial state it does not own", bTask.from)
	}
	for _, r := range e.rangesFor("/b/same.bin") {
		if r != "" {
			t.Fatalf("job B issued a Range request %q; it must start from byte 0", r)
		}
	}
	if filepath.Dir(aPartialPath) == filepath.Dir(bTask.path) {
		t.Fatalf("jobs A and B shared the staging directory %s", filepath.Dir(aPartialPath))
	}
	if filepath.Dir(jb.FinalPath) != e.downloadDir || filepath.Base(jb.FinalPath) != "same.bin" {
		t.Fatalf("unexpected final path %s", jb.FinalPath)
	}
	// A's cancelled staging (its own partial + control file) is gone; nothing in the destination was touched.
	if fileExistsT(e.job(t, a.ID).WorkDir) {
		t.Fatalf("cancelled job A's work directory was not removed")
	}
}

func TestD6_T01_EqualSizeCrossJobNoCorruption(t *testing.T) {
	runCrossJobCollision(t, 256<<10, 256<<10)
}

func TestD6_T02_DifferentSizeCrossJobNoCollision(t *testing.T) {
	runCrossJobCollision(t, 256<<10, 384<<10)
}

// The pre-fix layout is what made the corruption possible: both Jobs writing into the shared destination folder.
// This guards the test model itself - with a shared directory it must reproduce the Sandbox corruption.
func TestD6_ModelReproducesSharedDirectoryCorruption(t *testing.T) {
	e := newD6Env(t)
	urlA := e.payload("/a/same.bin", 256<<10, 101)
	urlB := e.payload("/b/same.bin", 256<<10, 202)
	dir := t.TempDir()
	ja := &Job{ID: "legacy_a", Source: urlA}
	e.eng.budget[ja.ID] = 80 << 10
	if _, err := e.eng.Start(context.Background(), ja, dir); err != nil {
		t.Fatal(err)
	}
	jb := &Job{ID: "legacy_b", Source: urlB}
	gid, err := e.eng.Start(context.Background(), jb, dir)
	if err != nil {
		t.Fatal(err)
	}
	got, _ := fileSHA(t, e.eng.task(gid).path)
	if got == e.sha("/b/same.bin") {
		t.Fatal("model failed to reproduce the shared-directory splice; the D-6 tests would prove nothing")
	}
}

// ---- D6-T03: same-Job retry resumes its own partial state ----------------------------------------------------------

func TestD6_T03_SameJobRetryResumes(t *testing.T) {
	e := newD6Env(t)
	url := e.payload("/a/retry.bin", 256<<10, 303)
	j := e.newDirectJob(t, "job_d6_retry", url)
	e.dispatch(t, j.ID, 100<<10)
	partialPath, partialBytes := e.partialBytes(t, j.ID)

	// The transfer fails (e.g. server outage); the FAILED Job keeps its staging for Retry.
	cur := e.job(t, j.ID)
	e.mgr.UpdateJobFromEngine(context.Background(), cur, &EngineStatus{Status: StatusFailed, Error: "connection reset"}, true)
	if got := e.job(t, j.ID); got.Status != StatusFailed || !fileExistsT(partialPath+".aria2") {
		t.Fatalf("failed job must keep its staged partial: status=%s", got.Status)
	}

	e.eng.budget[j.ID] = 0
	if _, err := e.mgr.Retry(context.Background(), j.ID); err != nil {
		t.Fatalf("retry: %v", err)
	}
	e.dispatch(t, j.ID, 0)
	retried := e.job(t, j.ID)
	tk := e.eng.task(retried.EngineID)
	if tk.from != partialBytes || tk.path != partialPath {
		t.Fatalf("retry did not resume its own partial: from=%d (want %d) path=%s", tk.from, partialBytes, tk.path)
	}
	e.observe(t, j.ID)
	done := e.job(t, j.ID)
	sha, _ := fileSHA(t, done.FinalPath)
	if done.Status != StatusCompleted || sha != e.sha("/a/retry.bin") || done.Engine != "aria2" || done.ID != j.ID {
		t.Fatalf("retry result: status=%s engine=%s sha=%s", done.Status, done.Engine, sha)
	}
	t.Logf("EVIDENCE | resumed from %d via ranges %v; final %s sha %s", tk.from, e.rangesFor("/a/retry.bin"), done.FinalPath, sha)
}

// ---- D6-T04: pause / resume keeps the engine task and staging ------------------------------------------------------

func TestD6_T04_PauseResumeKeepsStaging(t *testing.T) {
	e := newD6Env(t)
	url := e.payload("/a/pause.bin", 128<<10, 404)
	j := e.newDirectJob(t, "job_d6_pause", url)
	e.dispatch(t, j.ID, 40<<10)
	gid := e.job(t, j.ID).EngineID
	if _, err := e.mgr.Pause(context.Background(), j.ID); err != nil {
		t.Fatalf("pause: %v", err)
	}
	if got := e.job(t, j.ID); got.Status != StatusPaused || got.WorkDir == "" {
		t.Fatalf("paused job: status=%s workdir=%q", got.Status, got.WorkDir)
	}
	if !fileExistsT(e.job(t, j.ID).WorkDir) {
		t.Fatal("pause removed the staging directory")
	}
	if _, err := e.mgr.Resume(context.Background(), j.ID); err != nil {
		t.Fatalf("resume: %v", err)
	}
	if err := e.mgr.dispatchQueuedJob(context.Background(), &QueuedJob{JobID: j.ID, Action: QueueActionResume}); err != nil {
		t.Fatalf("dispatch resume: %v", err)
	}
	if got := e.job(t, j.ID); got.EngineID != gid {
		t.Fatalf("resume of a live engine task must keep its GID: %s -> %s", gid, got.EngineID)
	}
}

// ---- D6-T05: restart recovery ---------------------------------------------------------------------------------------

func TestD6_T05_RestartRecovery(t *testing.T) {
	e := newD6Env(t)
	urlLive := e.payload("/a/live.bin", 128<<10, 505)
	urlDone := e.payload("/a/done.bin", 128<<10, 506)
	live := e.newDirectJob(t, "job_d6_live", urlLive)
	e.dispatch(t, live.ID, 50<<10)
	done := e.newDirectJob(t, "job_d6_done", urlDone)
	e.dispatch(t, done.ID, 0) // completed in the engine while GoDownloader was "down": never observed

	// Restart: a new Manager over the same persisted state and the same (external) engine.
	restarted := NewManager(e.repo, e.mgr.engines, newFakeEventBus(), e.downloadDir, nil, e.dataDir)
	restarted.SetQueueRepository(e.queue)
	restarted.SetStorageService(e.storage)
	restarted.Recover(context.Background())

	if got := e.job(t, live.ID); got.Status != StatusDownloading || got.WorkDir == "" || !fileExistsT(got.WorkDir) {
		t.Fatalf("live staged job not reattached with its staging: status=%s", got.Status)
	}
	gotDone := e.job(t, done.ID)
	if gotDone.Status != StatusCompleted {
		t.Fatalf("job completed during downtime: status=%s (%s)", gotDone.Status, gotDone.Error)
	}
	sha, _ := fileSHA(t, gotDone.FinalPath)
	if sha != e.sha("/a/done.bin") || filepath.Dir(gotDone.FinalPath) != e.downloadDir {
		t.Fatalf("recovered completion not published correctly: %s sha %s", gotDone.FinalPath, sha)
	}
	if fileExistsT(gotDone.WorkDir) {
		t.Fatal("recovered completion left its staging directory")
	}
}

// ---- D6-T06: existing unrelated destination file -------------------------------------------------------------------

func TestD6_T06_ExistingDestinationFileIsPreserved(t *testing.T) {
	e := newD6Env(t)
	url := e.payload("/a/report.bin", 64<<10, 606)
	userFile := filepath.Join(e.downloadDir, "report.bin")
	userBytes := []byte("user-owned file that must never be overwritten")
	if err := os.WriteFile(userFile, userBytes, 0644); err != nil {
		t.Fatal(err)
	}
	j := e.newDirectJob(t, "job_d6_exist", url)
	e.dispatch(t, j.ID, 0)
	e.observe(t, j.ID)
	got := e.job(t, j.ID)
	if b, _ := os.ReadFile(userFile); !bytes.Equal(b, userBytes) {
		t.Fatal("existing destination file was modified")
	}
	sha, _ := fileSHA(t, got.FinalPath)
	if got.Status != StatusCompleted || got.FinalPath == userFile || sha != e.sha("/a/report.bin") {
		t.Fatalf("collision handling: status=%s final=%s", got.Status, got.FinalPath)
	}
	if filepath.Base(got.FinalPath) != "report (1).bin" {
		t.Fatalf("rename policy should publish report (1).bin, got %s", filepath.Base(got.FinalPath))
	}
}

// ---- D6-T07: concurrent same-name Jobs -----------------------------------------------------------------------------

func TestD6_T07_ConcurrentSameNameJobs(t *testing.T) {
	e := newD6Env(t)
	const n = 4
	ids := make([]string, n)
	for i := 0; i < n; i++ {
		p := fmt.Sprintf("/src%d/twin.bin", i)
		url := e.payload(p, 96<<10, int64(700+i))
		ids[i] = fmt.Sprintf("job_d6_twin%d", i)
		e.newDirectJob(t, ids[i], url)
		e.dispatch(t, ids[i], 0)
	}
	dirs := map[string]bool{}
	for _, id := range ids {
		d := filepath.Dir(e.eng.task(e.job(t, id).EngineID).path)
		if dirs[d] {
			t.Fatalf("two jobs shared staging directory %s", d)
		}
		dirs[d] = true
	}
	var wg sync.WaitGroup
	for _, id := range ids {
		wg.Add(1)
		go func(id string) { defer wg.Done(); e.observe(t, id) }(id)
	}
	wg.Wait()
	finals := map[string]bool{}
	for i, id := range ids {
		j := e.job(t, id)
		if j.Status != StatusCompleted {
			t.Fatalf("job %s: %s (%s)", id, j.Status, j.Error)
		}
		if finals[j.FinalPath] {
			t.Fatalf("two jobs published to %s", j.FinalPath)
		}
		finals[j.FinalPath] = true
		sha, _ := fileSHA(t, j.FinalPath)
		if sha != e.sha(fmt.Sprintf("/src%d/twin.bin", i)) {
			t.Fatalf("job %s published wrong content at %s", id, j.FinalPath)
		}
	}
}

// ---- D6-T10: legacy ambiguous artifacts ----------------------------------------------------------------------------

func TestD6_T10_LegacyAmbiguousArtifactsNotAdoptedNorDeleted(t *testing.T) {
	e := newD6Env(t)
	url := e.payload("/b/legacy.bin", 128<<10, 1001)
	// A pre-D-6 partial + control file in the shared destination, of unknown origin but matching length.
	strayPath := filepath.Join(e.downloadDir, "legacy.bin")
	stray := bytes.Repeat([]byte{0xAB}, 128<<10)
	ctl, _ := json.Marshal(aria2Control{Total: 128 << 10, Done: 60 << 10})
	if err := os.WriteFile(strayPath, stray, 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(strayPath+".aria2", ctl, 0644); err != nil {
		t.Fatal(err)
	}
	// A legacy (pre-D-6) Job: no WorkDir, failed earlier.
	legacy := &Job{ID: "job_d6_legacy", Source: url, Name: "legacy.bin", Status: StatusFailed, Type: TypeDownload, Engine: "aria2",
		DestinationDir: e.downloadDir, ConflictPolicy: ConflictPolicyRename, CreatedAt: time.Now(), UpdatedAt: time.Now()}
	if err := e.repo.Create(context.Background(), legacy); err != nil {
		t.Fatal(err)
	}
	if _, err := e.mgr.Retry(context.Background(), legacy.ID); err != nil {
		t.Fatalf("retry legacy: %v", err)
	}
	// Retry enqueues; the scheduler path assigns the Job-owned staging on the fresh start.
	e.dispatch(t, legacy.ID, 0)
	got := e.job(t, legacy.ID)
	if got.WorkDir == "" || got.Engine != "aria2" {
		t.Fatalf("legacy job not moved to Job-owned staging (workdir=%q engine=%s)", got.WorkDir, got.Engine)
	}
	if tk := e.eng.task(got.EngineID); tk.from != 0 || filepath.Dir(tk.path) != got.WorkDir {
		t.Fatalf("legacy job adopted ambiguous partial state: from=%d path=%s", tk.from, tk.path)
	}
	e.observe(t, legacy.ID)
	got = e.job(t, legacy.ID)
	sha, _ := fileSHA(t, got.FinalPath)
	if got.Status != StatusCompleted || sha != e.sha("/b/legacy.bin") {
		t.Fatalf("legacy job result: status=%s sha=%s", got.Status, sha)
	}
	// The ambiguous artifacts are neither adopted nor deleted.
	if b, _ := os.ReadFile(strayPath); !bytes.Equal(b, stray) || !fileExistsT(strayPath+".aria2") {
		t.Fatal("ambiguous legacy artifacts were modified or deleted")
	}
	if got.FinalPath == strayPath {
		t.Fatal("legacy job published over the ambiguous artifact")
	}
}

// ---- D6-T11: ownership-aware cleanup -------------------------------------------------------------------------------

func TestD6_T11_CleanupTouchesOnlyOwnedArtifacts(t *testing.T) {
	e := newD6Env(t)
	urlA := e.payload("/a/shared.bin", 128<<10, 1101)
	urlB := e.payload("/b/shared.bin", 128<<10, 1102)
	userFile := filepath.Join(e.downloadDir, "shared.bin")
	_ = os.WriteFile(userFile, []byte("user file"), 0644)
	_ = os.WriteFile(userFile+".aria2", []byte("user-or-legacy control file"), 0644)

	a := e.newDirectJob(t, "job_d6_own_a", urlA)
	b := e.newDirectJob(t, "job_d6_own_b", urlB)
	e.dispatch(t, a.ID, 30<<10)
	e.dispatch(t, b.ID, 30<<10)
	bPartial, _ := e.partialBytes(t, b.ID)

	if _, err := e.mgr.Cancel(context.Background(), a.ID); err != nil {
		t.Fatal(err)
	}
	if fileExistsT(e.job(t, a.ID).WorkDir) {
		t.Fatal("cancel did not remove the cancelled job's own staging")
	}
	if !fileExistsT(bPartial) || !fileExistsT(bPartial+".aria2") || !fileExistsT(userFile) || !fileExistsT(userFile+".aria2") {
		t.Fatal("cancel of job A touched job B's or the user's files")
	}

	// B fails, keeps its staging; deleting B (keep files) removes only B's staging.
	e.mgr.UpdateJobFromEngine(context.Background(), e.job(t, b.ID), &EngineStatus{Status: StatusFailed, Error: "x"}, true)
	if !fileExistsT(bPartial) {
		t.Fatal("failed job lost its staging")
	}
	if err := e.mgr.Delete(context.Background(), b.ID, DeleteJobOptions{DeleteFiles: true}); err != nil {
		t.Fatalf("delete failed staged job: %v", err)
	}
	if fileExistsT(filepath.Dir(bPartial)) {
		t.Fatal("delete did not remove the job's staging directory")
	}
	if !fileExistsT(userFile) || !fileExistsT(userFile+".aria2") {
		t.Fatal("delete touched the user's files")
	}
}

// Startup cleanup keeps a FAILED staged Job's partial (Retry resumes it) and removes a terminal Job's staging.
func TestD6_T11_StartupCleanupPreservesFailedStagedJob(t *testing.T) {
	e := newD6Env(t)
	urlF := e.payload("/a/f.bin", 64<<10, 1201)
	urlC := e.payload("/a/c.bin", 64<<10, 1202)
	f := e.newDirectJob(t, "job_d6_failed", urlF)
	e.dispatch(t, f.ID, 20<<10)
	e.mgr.UpdateJobFromEngine(context.Background(), e.job(t, f.ID), &EngineStatus{Status: StatusFailed, Error: "x"}, true)
	c := e.newDirectJob(t, "job_d6_cancelled", urlC)
	e.dispatch(t, c.ID, 20<<10)
	// Simulate a cancelled job whose staging survived (e.g. the file was still locked at cancel time).
	cj := e.job(t, c.ID)
	cj.Status = StatusCancelled
	_ = e.repo.Update(context.Background(), cj)

	restarted := NewManager(e.repo, e.mgr.engines, newFakeEventBus(), e.downloadDir, nil, e.dataDir)
	restarted.SetQueueRepository(e.queue)
	restarted.SetStorageService(e.storage)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	restarted.StartBackgroundTasks(ctx)
	defer restarted.Stop()

	if !fileExistsT(e.job(t, f.ID).WorkDir) {
		t.Fatal("startup cleanup removed a FAILED staged job's partial state")
	}
	if fileExistsT(cj.WorkDir) {
		t.Fatal("startup cleanup kept a cancelled job's staging")
	}
}

// ---- D6-T12: engine binding ----------------------------------------------------------------------------------------

func TestD6_T12_EngineBindingPreserved(t *testing.T) {
	e := newD6Env(t)
	url := e.payload("/a/bind.bin", 64<<10, 1301)
	j := e.newDirectJob(t, "job_d6_bind", url)
	if j.Engine != "aria2" || j.Type != TypeDownload {
		t.Fatalf("binding at creation: %s/%s", j.Engine, j.Type)
	}
	e.dispatch(t, j.ID, 20<<10)
	e.mgr.UpdateJobFromEngine(context.Background(), e.job(t, j.ID), &EngineStatus{Status: StatusFailed, Error: "x"}, true)
	if _, err := e.mgr.Retry(context.Background(), j.ID); err != nil {
		t.Fatal(err)
	}
	e.dispatch(t, j.ID, 0)
	got := e.job(t, j.ID)
	if got.Engine != "aria2" || got.Type != TypeDownload || got.WorkDir != j.WorkDir {
		t.Fatalf("retry changed binding: engine=%s type=%s workdir %q -> %q", got.Engine, got.Type, j.WorkDir, got.WorkDir)
	}
	for _, s := range e.eng.started {
		if !strings.HasPrefix(s, j.ID+"|") {
			continue
		}
		if dir := strings.SplitN(s, "|", 2)[1]; dir != j.WorkDir {
			t.Fatalf("engine started outside the job's staging: %s", dir)
		}
	}
}

// New direct Jobs are created with a Job-owned work directory under the temporary directory, keyed by the Job ID.
func TestD6_CreateAssignsJobOwnedStaging(t *testing.T) {
	e := newD6Env(t)
	url := e.payload("/a/create.bin", 1<<10, 1401)
	j, err := e.mgr.CreateWithOptions(context.Background(), url, CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if err := e.mgr.dispatchQueuedJob(context.Background(), &QueuedJob{JobID: j.ID, Action: QueueActionStart}); err != nil {
		t.Fatalf("dispatch: %v", err)
	}
	want := filepath.Join(e.dataDir, "tmp", j.ID)
	if j.Type != TypeDownload || j.Engine != "aria2" || j.WorkDir != want {
		t.Fatalf("direct job staging: type=%s engine=%s workdir=%q want %q", j.Type, j.Engine, j.WorkDir, want)
	}
	if err := storage.ValidateWorkDirMarker(j.WorkDir, j.ID); err != nil {
		t.Fatalf("staging not marked as owned by the job: %v", err)
	}
}
