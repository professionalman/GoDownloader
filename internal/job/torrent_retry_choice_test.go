package job

import (
	"context"
	"testing"
	"time"

	"downloader/internal/networkpolicy"
)

// retryExecRepo reports a previous dispatch attempt when started is true.
type retryExecRepo struct {
	*covExecRepo
	started bool
}

func (r *retryExecRepo) GetLatestExecution(_ context.Context, jobID string) (*JobExecution, error) {
	if !r.started {
		return nil, nil
	}
	return &JobExecution{ID: "exec-1", JobID: jobID, AttemptNumber: 1}, nil
}
func (r *retryExecRepo) CreateExecution(context.Context, *JobExecution) error { return nil }

// prioTorrentEngine applies SetFilePriorities to the files it reports, like qBittorrent does.
type prioTorrentEngine struct {
	*mockTorrentEngine
}

func (p *prioTorrentEngine) SetFilePriorities(_ context.Context, _ string, sel []TorrentFileSelection) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	files := append([]TorrentFile(nil), p.filesToReturn...)
	for _, s := range sel {
		for i := range files {
			if files[i].Index == s.Index {
				files[i].Priority = s.Priority
				files[i].Selected = s.Priority != PrioritySkip
			}
		}
	}
	p.filesToReturn = files
	return nil
}

func waitJob(t *testing.T, repo *fakeJobRepository, id string, ok func(*Job) bool) *Job {
	t.Helper()
	for i := 0; i < 50; i++ {
		if j, _ := repo.GetByID(context.Background(), id); j != nil && ok(j) {
			return j
		}
		time.Sleep(100 * time.Millisecond)
	}
	j, _ := repo.GetByID(context.Background(), id)
	t.Fatalf("job %s did not reach the expected state; last: %+v", id, j)
	return nil
}

// startedThenFailedTorrent creates a two-file torrent job, starts it with file 0 at high priority, file 1 skipped and
// a ratio seeding policy, and then marks it failed (as an engine failure would).
func startedThenFailedTorrent(t *testing.T, started bool) (*Manager, *fakeJobRepository, *fakeTorrentRepository, *mockTorrentEngine, string) {
	t.Helper()
	mockEng := &mockTorrentEngine{
		infoToReturn: &TorrentInfo{Name: "Two files", InfoHash: "0123456789abcdef0123456789abcdef01234567", TotalSize: 300},
		filesToReturn: []TorrentFile{
			{Index: 0, Path: "a.iso", Size: 100, Selected: true, Priority: PriorityNormal},
			{Index: 1, Path: "b.iso", Size: 200, Selected: true, Priority: PriorityNormal},
		},
	}
	repo := newFakeJobRepository()
	torrentRepo := newFakeTorrentRepository(repo)
	mgr := NewManager(repo, &mockEngineRegistry{eng: &prioTorrentEngine{mockEng}}, newFakeEventBus(), t.TempDir(), torrentRepo)
	mgr.SetMetadataTimeoutSeconds(10)
	ctx := context.Background()
	j, err := mgr.Create(ctx, "magnet:?xt=urn:btih:0123456789abcdef0123456789abcdef01234567")
	if err != nil {
		t.Fatal(err)
	}
	waitJob(t, repo, j.ID, func(x *Job) bool { return x.Status == StatusAwaitingSelection })
	ratio := 1.5
	policy := networkpolicy.SeedingPolicy{Mode: networkpolicy.SeedingModeRatio, RatioLimit: &ratio}
	if _, err := mgr.StartTorrentWithPolicy(ctx, j.ID, []TorrentFileSelection{{Index: 0, Priority: PriorityHigh}, {Index: 1, Priority: PrioritySkip}}, policy); err != nil {
		t.Fatalf("start: %v", err)
	}
	cur, _ := repo.GetByID(ctx, j.ID)
	cur.Status = StatusFailed
	cur.Error = "engine failure"
	if err := repo.Update(ctx, cur); err != nil {
		t.Fatal(err)
	}
	// the retry only consults the latest dispatch attempt
	mgr.SetExecutionRepository(&retryExecRepo{covExecRepo: newCovExecRepo(), started: started})
	return mgr, repo, torrentRepo, mockEng, j.ID
}

func TestRetryTorrent_ReusesConfirmedSelection(t *testing.T) {
	mgr, repo, torrentRepo, _, id := startedThenFailedTorrent(t, true)
	ctx := context.Background()
	r, err := mgr.Retry(ctx, id)
	if err != nil || r == nil || r.Status != StatusAnalyzing {
		t.Fatalf("Retry = %+v, %v", r, err)
	}
	j := waitJob(t, repo, id, func(x *Job) bool { return x.Status == StatusQueued || x.Status == StatusDownloading })
	if j.Error != "" {
		t.Errorf("error = %q", j.Error)
	}
	files, _ := torrentRepo.GetTorrentFiles(ctx, id)
	got := map[int]string{}
	for _, f := range files {
		if f.Selected {
			got[f.FileIndex] = f.Priority
		} else {
			got[f.FileIndex] = "skipped"
		}
	}
	if got[0] != string(PriorityHigh) || got[1] != "skipped" {
		t.Errorf("selection after retry = %v, want file 0 high and file 1 skipped", got)
	}
	rec, _ := torrentRepo.GetTorrentJob(ctx, id)
	if rec == nil || rec.SeedingPolicy.Mode != networkpolicy.SeedingModeRatio || rec.SeedingPolicy.RatioLimit == nil || *rec.SeedingPolicy.RatioLimit != 1.5 {
		t.Errorf("seeding policy after retry = %+v", rec)
	}
	if _, pending := mgr.retryChoices.Load(id); pending {
		t.Error("retry choice not consumed")
	}
}

func TestRetryTorrent_AsksAgainWhenFileListChanged(t *testing.T) {
	mgr, repo, _, eng, id := startedThenFailedTorrent(t, true)
	eng.mu.Lock()
	eng.filesToReturn = []TorrentFile{{Index: 0, Path: "a.iso", Size: 999, Selected: true, Priority: PriorityNormal}, {Index: 1, Path: "b.iso", Size: 200, Selected: true, Priority: PriorityNormal}}
	eng.mu.Unlock()
	if _, err := mgr.Retry(context.Background(), id); err != nil {
		t.Fatal(err)
	}
	waitJob(t, repo, id, func(x *Job) bool { return x.Status == StatusAwaitingSelection })
	time.Sleep(200 * time.Millisecond)
	if j, _ := repo.GetByID(context.Background(), id); j.Status != StatusAwaitingSelection {
		t.Errorf("status = %s, want awaiting_selection", j.Status)
	}
}

func TestRetryTorrent_NeverStartedAsksForSelection(t *testing.T) {
	mgr, repo, _, _, id := startedThenFailedTorrent(t, false)
	if _, err := mgr.Retry(context.Background(), id); err != nil {
		t.Fatal(err)
	}
	waitJob(t, repo, id, func(x *Job) bool { return x.Status == StatusAwaitingSelection })
	time.Sleep(200 * time.Millisecond)
	if j, _ := repo.GetByID(context.Background(), id); j.Status != StatusAwaitingSelection {
		t.Errorf("status = %s, want awaiting_selection", j.Status)
	}
}

func TestSameTorrentFileList(t *testing.T) {
	a := []TorrentFileRecord{{FileIndex: 0, Path: "x", Size: 1}, {FileIndex: 1, Path: "y", Size: 2}}
	if !sameTorrentFileList(a, []TorrentFileRecord{a[1], a[0]}) {
		t.Error("same files in another order must match")
	}
	for _, b := range [][]TorrentFileRecord{
		a[:1],
		{{FileIndex: 0, Path: "x", Size: 1}, {FileIndex: 2, Path: "y", Size: 2}},
		{{FileIndex: 0, Path: "x", Size: 1}, {FileIndex: 1, Path: "z", Size: 2}},
	} {
		if sameTorrentFileList(a, b) {
			t.Errorf("unexpected match with %v", b)
		}
	}
}
