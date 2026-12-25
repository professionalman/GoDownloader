package job_test

import (
	"context"
	"sync"
	"testing"
	"time"

	"downloader/internal/engine/nativehttp"
	"downloader/internal/job"
)

// signalEngine finishes a download right after its status was read for the first time, and says so.
type signalEngine struct {
	fakeEngine
	mu     sync.Mutex
	notify func(string)
	reads  int
	ended  time.Time
}

func (s *signalEngine) NotifyFinished(f func(string)) { s.notify = f }

func (s *signalEngine) Start(context.Context, *job.Job, string) (string, error) { return "id", nil }

func (s *signalEngine) Status(_ context.Context, j *job.Job) (*job.EngineStatus, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.reads++; s.reads == 1 {
		time.AfterFunc(50*time.Millisecond, func() {
			s.mu.Lock()
			s.ended = time.Now()
			s.mu.Unlock()
			s.notify(j.ID)
		})
	}
	if s.ended.IsZero() {
		return &job.EngineStatus{Status: job.StatusDownloading}, nil
	}
	return &job.EngineStatus{Status: job.StatusFailed, Error: "the end"}, nil
}

// The status of a download is read once a second. Its end does not wait for that.
func TestEndOfADownloadIsNoticedAtOnce(t *testing.T) {
	ctx := context.Background()
	e := newNetworkEnv(t, false)
	engine := &signalEngine{}
	e.registry.Register(nativehttp.EngineName, engine)
	e.run(t)
	j, err := e.manager.Create(ctx, "https://example.com/a.zip")
	if err != nil {
		t.Fatal(err)
	}
	e.waitStatus(t, j.ID, job.StatusFailed)
	engine.mu.Lock()
	defer engine.mu.Unlock()
	if took := time.Since(engine.ended); took > 700*time.Millisecond {
		t.Errorf("noticed after %s", took)
	}
}
