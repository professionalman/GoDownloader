package job_test

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"downloader/internal/engine/nativehttp"
	"downloader/internal/hours"
	"downloader/internal/job"
)

// hoursEnv is a running manager whose clock the test sets. One download at a time.
type hoursEnv struct {
	*networkEnv
	governed bool // with a resource governor, as in the application
	clock    atomic.Pointer[time.Time]
	stop     func()
}

func newHoursEnv(t *testing.T, governed bool) *hoursEnv {
	t.Helper()
	e := &hoursEnv{networkEnv: newNetworkEnv(t, false), governed: governed}
	// With several connections the engine asks again when the server sends nothing for a while.
	e.save(t, `{"network":{"directConnections":{"split":1,"maxConnectionsPerServer":1,"minSplitSizeBytes":20971520}}}`)
	if _, err := e.settings.UpdateQueueSettings(context.Background(), 1); err != nil {
		t.Fatal(err)
	}
	e.setTimes(t, hours.Hours{Enabled: true, From: "23:00", To: "07:00", Days: []int{0, 1, 2, 3, 4, 5, 6}})
	e.setClock(t, "2030-01-07 12:00")
	e.start(t)
	return e
}

func (e *hoursEnv) setTimes(t *testing.T, h hours.Hours) {
	t.Helper()
	if _, err := e.settings.UpdateDownloadHours(context.Background(), h); err != nil {
		t.Fatal(err)
	}
}

func (e *hoursEnv) setClock(t *testing.T, text string) {
	t.Helper()
	now, err := time.ParseInLocation("2006-01-02 15:04", text, time.Local)
	if err != nil {
		t.Fatal(err)
	}
	e.clock.Store(&now)
}

// at is what happens at this time.
func (e *hoursEnv) at(t *testing.T, text string) {
	t.Helper()
	e.setClock(t, text)
	e.manager.ApplyHours(context.Background())
}

// start gives the test a new manager on the same data, as after a start of GoDownloader.
func (e *hoursEnv) start(t *testing.T) {
	t.Helper()
	if e.stop != nil {
		e.stop()
	}
	e.registry.Register(nativehttp.EngineName, nativehttp.New(e.history)) // the old one has ended
	e.restart(e.storage())
	if e.governed {
		e.manager.SetResourceGovernor(job.NewResourceGovernor(job.DefaultResourceGovernorConfig(), func() int { return 1 }))
	}
	e.manager.GetScheduler().SetClock(func() time.Time { return *e.clock.Load() })
	ctx, cancel := context.WithCancel(context.Background())
	e.manager.StartBackgroundTasks(ctx)
	e.stop = sync.OnceFunc(func() {
		cancel()
		e.manager.Stop()
	})
	t.Cleanup(e.stop)
}

func (e *hoursEnv) add(t *testing.T, url string) string {
	t.Helper()
	j, err := e.manager.Create(context.Background(), url)
	if err != nil {
		t.Fatal(err)
	}
	return j.ID
}

func (e *hoursEnv) waitFor(t *testing.T, id, what string, cond func(*job.Job) bool) *job.Job {
	t.Helper()
	var j *job.Job
	for end := time.Now().Add(20 * time.Second); time.Now().Before(end); time.Sleep(10 * time.Millisecond) {
		if j, _ = e.jobs.GetByID(context.Background(), id); j != nil && cond(j) {
			return j
		}
	}
	t.Fatalf("%s: %+v", what, j)
	return nil
}

func (e *hoursEnv) waitDownloading(t *testing.T, id string) {
	t.Helper()
	e.waitFor(t, id, "it does not load", func(j *job.Job) bool { return j.Status == job.StatusDownloading && j.CompletedBytes >= heldPart })
}

// reason is why the queue says that a download waits, with the time at which it begins.
func (e *hoursEnv) reason(t *testing.T, id string) string {
	t.Helper()
	q, err := e.manager.GetQueueSnapshot(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	for _, item := range q.Items {
		if item.JobID != id {
			continue
		}
		if q.HoursBeginAt != nil {
			return item.WaitingReason + " " + q.HoursBeginAt.Format("2006-01-02 15:04")
		}
		return item.WaitingReason
	}
	return "not in the queue"
}

const heldPart = 1 << 20

// heldServer sends the beginning of each file at once, and everything else after release. It notes every request.
type heldServer struct {
	*httptest.Server
	content  []byte
	noRanges bool
	release  func()

	mu    sync.Mutex
	asked []string
}

func newHeldServer(t *testing.T) *heldServer {
	s := &heldServer{content: bytes.Repeat([]byte("0123456789abcdef"), 3*heldPart/16)}
	released := make(chan struct{})
	s.release = sync.OnceFunc(func() { close(released) })
	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		s.asked = append(s.asked, strings.TrimSpace(r.URL.Path+" "+r.Header.Get("Range")))
		s.mu.Unlock()
		w.Header().Set("ETag", `"v1"`)
		offset := 0
		if s.noRanges {
			w.Header().Set("Accept-Ranges", "none")
		} else {
			w.Header().Set("Accept-Ranges", "bytes")
			if _, err := fmt.Sscanf(r.Header.Get("Range"), "bytes=%d-", &offset); err == nil {
				w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", offset, len(s.content)-1, len(s.content)))
			}
		}
		w.Header().Set("Content-Length", fmt.Sprint(len(s.content)-offset))
		first := heldPart
		if offset > 0 {
			w.WriteHeader(http.StatusPartialContent)
			first = offset
		}
		_, _ = w.Write(s.content[offset:first])
		_ = http.NewResponseController(w).Flush()
		select {
		case <-released:
			_, _ = w.Write(s.content[first:])
		case <-r.Context().Done():
		}
	}))
	t.Cleanup(s.Close)
	t.Cleanup(s.release)
	return s
}

func (s *heldServer) requests() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.asked)
}

func (e *hoursEnv) assertLoaded(t *testing.T, id string, s *heldServer) {
	t.Helper()
	j := e.waitFor(t, id, "it does not finish", func(j *job.Job) bool { return j.Status == job.StatusCompleted })
	if got, err := os.ReadFile(j.FinalPath); err != nil || !bytes.Equal(got, s.content) {
		t.Errorf("the file is not the one of the server: %d bytes, %v", len(got), err)
	}
}

// Downloads begin in the evening and stop in the morning. In the next evening, the one that had begun continues first.
func TestDownloadTimes(t *testing.T) {
	e, s := newHoursEnv(t, true), newHeldServer(t)
	first, second := e.add(t, s.URL+"/first.bin"), e.add(t, s.URL+"/second.bin")
	time.Sleep(100 * time.Millisecond)
	if got := s.requests(); len(got) != 0 {
		t.Fatalf("loaded at noon: %v", got)
	}
	for _, id := range []string{first, second} {
		if got := e.reason(t, id); got != "waiting_for_hours 2030-01-07 23:00" {
			t.Errorf("the queue says %q", got)
		}
	}
	if a, err := e.manager.Activity(context.Background()); err != nil || a != (job.Activity{Queued: 2, Held: true}) {
		t.Errorf("activity %+v, %v", a, err)
	}

	e.at(t, "2030-01-07 23:00")
	e.waitDownloading(t, first)
	if got := e.reason(t, second); got != "waiting_for_slot" {
		t.Errorf("the queue says %q", got)
	}
	if a, err := e.manager.Activity(context.Background()); err != nil || a != (job.Activity{Running: true, Queued: 1}) {
		t.Errorf("activity %+v, %v", a, err)
	}
	if _, err := e.manager.Pause(context.Background(), second); err != nil {
		t.Fatal(err)
	}
	if a, err := e.manager.Activity(context.Background()); err != nil || a != (job.Activity{Running: true, Paused: 1}) {
		t.Errorf("activity with a paused download %+v, %v", a, err)
	}
	if _, err := e.manager.Resume(context.Background(), second); err != nil {
		t.Fatal(err)
	}

	e.at(t, "2030-01-08 07:00")
	stopped := e.waitFor(t, first, "it goes on in the morning", func(j *job.Job) bool { return j.Status == job.StatusQueued })
	if stopped.CompletedBytes < heldPart {
		t.Errorf("only %d bytes are kept", stopped.CompletedBytes)
	}
	time.Sleep(100 * time.Millisecond)
	if got := s.requests(); len(got) != 1 {
		t.Fatalf("loaded in the morning: %v", got)
	}
	if got := e.reason(t, first); got != "waiting_for_hours 2030-01-08 23:00" {
		t.Errorf("the queue says %q", got)
	}

	s.release()
	e.at(t, "2030-01-08 23:30")
	e.assertLoaded(t, first, s)
	e.assertLoaded(t, second, s)
	want := []string{"/first.bin", fmt.Sprintf("/first.bin bytes=%d-", heldPart), "/second.bin"}
	if got := s.requests(); !slices.Equal(got, want) {
		t.Errorf("requests %q, want %q", got, want)
	}
}

// "Start now" means now, and until the download is finished: also after a pause and after a restart.
func TestStartNowIgnoresTheDownloadTimes(t *testing.T) {
	ctx := context.Background()
	e, s := newHoursEnv(t, true), newHeldServer(t)
	now, later := e.add(t, s.URL+"/now.bin"), e.add(t, s.URL+"/later.bin")
	if _, err := e.manager.RunNow(ctx, now); err != nil {
		t.Fatal(err)
	}
	e.waitDownloading(t, now)
	e.at(t, "2030-01-07 12:10")
	if _, err := e.manager.Pause(ctx, now); err != nil { // fails when the download times had paused it
		t.Fatal(err)
	}
	if _, err := e.manager.Resume(ctx, now); err != nil {
		t.Fatal(err)
	}
	e.waitDownloading(t, now)

	e.start(t)
	e.at(t, "2030-01-07 12:20")
	s.release()
	e.assertLoaded(t, now, s)
	if got := e.reason(t, later); got != "waiting_for_hours 2030-01-07 23:00" {
		t.Errorf("the queue says %q about the other download", got)
	}

	if _, err := e.manager.RunNow(ctx, later); err != nil {
		t.Fatal(err)
	}
	if ids, err := e.settings.HoursIgnoredBy(ctx); err != nil || !slices.Equal(ids, []string{later}) {
		t.Errorf("not held back: %v, %v; want only %s", ids, err, later)
	}
	e.assertLoaded(t, later, s)
}

// "Start next" within the download times changes only the order: nothing goes on when they end.
func TestStartNextKeepsTheDownloadTimes(t *testing.T) {
	ctx := context.Background()
	e, s := newHoursEnv(t, true), newHeldServer(t)
	e.at(t, "2030-01-07 23:00")
	running, waiting, next := e.add(t, s.URL+"/running.bin"), e.add(t, s.URL+"/waiting.bin"), e.add(t, s.URL+"/next.bin")
	e.waitDownloading(t, running)
	if _, err := e.manager.RunNow(ctx, next); err != nil {
		t.Fatal(err)
	}

	e.at(t, "2030-01-08 07:00")
	e.waitFor(t, running, "it goes on in the morning", func(j *job.Job) bool { return j.Status == job.StatusQueued })
	time.Sleep(100 * time.Millisecond)
	if got := s.requests(); len(got) != 1 {
		t.Fatalf("loaded in the morning: %v", got)
	}
	for _, id := range []string{running, waiting, next} {
		if got := e.reason(t, id); got != "waiting_for_hours 2030-01-08 23:00" {
			t.Errorf("the queue says %q", got)
		}
	}

	s.release()
	e.at(t, "2030-01-08 23:00")
	e.assertLoaded(t, waiting, s)
	var order []string
	for _, r := range s.requests() {
		if path, _, _ := strings.Cut(r, " "); len(order) == 0 || order[len(order)-1] != path {
			order = append(order, path)
		}
	}
	if want := []string{"/running.bin", "/next.bin", "/running.bin", "/waiting.bin"}; !slices.Equal(order, want) {
		t.Errorf("loaded in the order %v, want %v", order, want)
	}
}

// A server that cannot continue a download would have to send everything again the next evening, and the evening after.
func TestDownloadThatCannotContinueIsFinished(t *testing.T) {
	e, s := newHoursEnv(t, true), newHeldServer(t)
	s.noRanges = true
	e.at(t, "2030-01-07 23:00")
	id := e.add(t, s.URL+"/file.bin")
	e.waitDownloading(t, id)
	e.at(t, "2030-01-08 07:00")
	e.at(t, "2030-01-08 08:00")
	s.release()
	e.assertLoaded(t, id, s)
	if got := s.requests(); len(got) != 1 {
		t.Errorf("requests %q, want one", got)
	}
}

func TestDownloadTimesAreSwitchedOff(t *testing.T) {
	for name, governed := range map[string]bool{"with a governor": true, "without a governor": false} {
		t.Run(name, func(t *testing.T) { testDownloadTimesAreSwitchedOff(t, governed) })
	}
}

func testDownloadTimesAreSwitchedOff(t *testing.T, governed bool) {
	ctx := context.Background()
	e, s := newHoursEnv(t, governed), newHeldServer(t)
	s.release()
	paused, waiting := e.add(t, s.URL+"/paused.bin"), e.add(t, s.URL+"/waiting.bin")
	if _, err := e.manager.Pause(ctx, paused); err != nil {
		t.Fatal(err)
	}
	time.Sleep(100 * time.Millisecond)
	if got := s.requests(); len(got) != 0 {
		t.Fatalf("loaded at noon: %v", got)
	}
	e.setTimes(t, hours.Default())
	e.manager.ApplyHours(ctx)
	e.assertLoaded(t, waiting, s)
	if j, err := e.jobs.GetByID(ctx, paused); err != nil || j.Status != job.StatusPaused {
		t.Errorf("the download that the user paused is %+v, %v", j, err)
	}
	if got := e.reason(t, paused); got != "paused_by_user" {
		t.Errorf("the queue says %q", got)
	}
	if left, err := os.ReadDir(filepath.Join(e.dir, "downloads")); err != nil || len(left) != 1 {
		t.Errorf("files %v, %v", left, err)
	}
}
