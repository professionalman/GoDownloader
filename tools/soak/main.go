// Command soak is a stress test of the download core. It downloads from a local server that misbehaves in several ways,
// while it pauses, resumes, cancels, retries and deletes at random, and it restarts the core halfway. It compares every
// finished file byte by byte and watches memory, goroutines, handles and the size of the database. Only the files of the kind
// "slow" come at a limited speed, so that there are always downloads to pause.
//
//	go run ./tools/soak                     one minute
//	go run ./tools/soak -duration 10m -seed 7
//
// Exit code 1 means a wrong file, a stuck download, files left behind, or a leak. The data is then kept for a look.
// The seed fixes the files and the choices, not the timing, so a repetition is similar but not identical.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"log"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"time"

	"downloader/internal/app"
	"downloader/internal/config"
	"downloader/internal/job"
	"downloader/internal/securestore"
)

const (
	workers      = 3                // goroutines that act at random
	atOnce       = 8                // downloads that run at the same time
	maxAlive     = 300 << 20        // bytes of all downloads that exist at a time; the disk needs about twice as much
	roundLength  = 12 * time.Second // random actions, before everything has to finish
	finishWithin = 2 * time.Minute  // and how long that may take
	maxFailures  = 5                // of one download, more means that it never finishes
)

func main() {
	duration := flag.Duration("duration", time.Minute, "how long to run")
	seed := flag.Uint64("seed", uint64(time.Now().UnixNano())%1_000_000, "seed of the random choices")
	flag.Parse()
	ok, err := run(*duration, *seed)
	if err != nil {
		fmt.Fprintln(os.Stderr, "soak:", err)
	}
	if err != nil || !ok {
		os.Exit(1)
	}
}

// item is one download. Whoever checks or deletes it holds the lock; other actions share it.
type item struct {
	sync.RWMutex
	id, path string
	file     *remoteFile
	failures int
	gone     bool
}

type soak struct {
	root   string
	cfg    *config.Config
	core   *app.App
	stop   context.CancelFunc
	server *fileServer
	url    string

	mu       sync.Mutex
	items    []*item
	nextID   uint64
	alive    int64
	counts   map[string]int
	refusals map[string]int
	problems []string
}

func run(duration time.Duration, seed uint64) (bool, error) {
	root, err := os.MkdirTemp("", "godownloader-soak-")
	if err != nil {
		return false, err
	}
	keep := true
	defer func() {
		if !keep {
			_ = os.RemoveAll(root)
		}
	}()

	if err := isolate(); err != nil {
		return false, err
	}

	logFile, err := os.Create(filepath.Join(root, "soak.log"))
	if err != nil {
		return false, err
	}
	defer logFile.Close()
	log.SetOutput(logFile)
	defer log.SetOutput(os.Stderr)

	files := &fileServer{files: map[string]*remoteFile{}}
	server := httptest.NewUnstartedServer(files)
	server.Config.ErrorLog = log.New(io.Discard, "", 0)
	server.Start()
	defer server.Close()

	s := &soak{root: root, server: files, url: server.URL, counts: map[string]int{}, refusals: map[string]int{}}
	s.cfg = config.New()
	s.cfg.DownloadDir = filepath.Join(root, "downloads")
	s.cfg.DataDir = filepath.Join(root, "data")
	s.cfg.DirectEngine = "native"
	// Nothing outside of the test may be used: no engines and tools that happen to run or to be installed here.
	s.cfg.Aria2RPCURL = "http://127.0.0.1:1/jsonrpc"
	s.cfg.QBitURL = "http://127.0.0.1:1"
	s.cfg.YtdlpPath = filepath.Join(root, "missing-yt-dlp.exe")
	s.cfg.FFmpegPath = filepath.Join(root, "missing-ffmpeg.exe")
	if err := s.start(); err != nil {
		return false, err
	}

	fmt.Printf("soak: seed %d, %s, data in %s\n", seed, duration, root)
	fmt.Println("round  finished  goroutines  handles  heap MB  database MB")
	begin := time.Now()
	restarted := false
	var levels []level
	for round := 0; round < 3 || time.Since(begin) < duration; round++ {
		s.actAtRandom(seed, round, roundLength)
		if !restarted && round > 0 && time.Since(begin) > duration/2 {
			// In the middle of the downloads, so that they have to continue after the restart.
			restarted = true
			if err := s.shutdown(); err != nil {
				s.problem("shutting down: %v", err)
			}
			if err := s.start(); err != nil {
				return false, err
			}
			fmt.Println("       core restarted")
		}
		s.finishAll()
		if len(s.problems) > 0 {
			break
		}
		l := s.measure()
		levels = append(levels, l)
		fmt.Printf("%5d  %8d  %10d  %7d  %7.1f  %11.1f\n", round+1, s.counts["finished"], l.goroutines, l.handles, l.heap, l.database)
	}
	if err := s.shutdown(); err != nil {
		s.problem("shutting down: %v", err)
	}
	s.checkLevels(levels)

	fmt.Println("actions: ", summary(s.counts))
	fmt.Println("refused: ", summary(s.refusals))
	if len(s.problems) > 0 {
		for _, p := range s.problems {
			fmt.Println("PROBLEM: ", p)
		}
		fmt.Printf("soak: FAILED with seed %d; data and soak.log are in %s\n", seed, root)
		return false, nil
	}
	fmt.Printf("soak: ok after %s\n", time.Since(begin).Round(time.Second))
	keep = false
	_ = logFile.Close()
	return true, nil
}

// isolate makes the core ignore variables that are set for a real GoDownloader on this PC: with their folders, the test
// would download there and delete unfinished files.
func isolate() error {
	for _, entry := range os.Environ() {
		name, _, _ := strings.Cut(entry, "=")
		for _, own := range []string{"DEFAULT_", "QBIT_", "ARIA2_", "GODOWNLOADER_", "V0.7_", "TRACKER_", "MANAGE_QBIT_", "MAX_CONCURRENT_",
			"MIN_FREE_SPACE_", "DOWNLOAD_DIR", "TEMP_DIR", "DATA_DIR", "DIRECT_ENGINE", "YTDLP_PATH", "FFMPEG_PATH", "GLOBAL_", "TORRENT_"} {
			if strings.HasPrefix(strings.ToUpper(name), own) {
				if err := os.Unsetenv(name); err != nil {
					return err
				}
				break
			}
		}
	}
	// The usual reserve of 1 GB is not needed here.
	return os.Setenv("MIN_FREE_SPACE_BYTES", "1048576")
}

func (s *soak) start() error {
	// The key of the saved passwords gets a name of its own, so the one of an installed GoDownloader stays untouched. The
	// core reads it only here, and the test saves no passwords. So it can go at once, and an interrupted test leaves none.
	target := fmt.Sprintf("GoDownloader/Soak/%d-%d", os.Getpid(), time.Now().UnixNano())
	if err := os.Setenv("GODOWNLOADER_KEY_TARGET", target); err != nil {
		return err
	}
	defer func() { _ = securestore.NewDefaultKeyProvider().DeleteKey(target) }()
	core, err := app.New(context.Background(), s.cfg, app.WithDBPath(filepath.Join(s.root, "downloader.db")))
	if err != nil {
		return err
	}
	s.core = core
	ctx, cancel := context.WithCancel(context.Background())
	s.stop = cancel
	if err := s.cfg.EnsureDirectories(); err != nil {
		return err
	}
	if _, err := core.Settings().UpdateQueueSettings(ctx, atOnce); err != nil {
		return err
	}
	return core.Start(ctx)
}

func (s *soak) shutdown() error {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	err := s.core.Shutdown(ctx)
	s.stop()
	return err
}

func (s *soak) problem(format string, args ...any) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.problems = append(s.problems, fmt.Sprintf(format, args...))
}

func (s *soak) count(what string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.counts[what]++
}

// refused notes an action that the core did not carry out. That is normal here: the download has often gone on to
// another state between the choice and the action.
func (s *soak) refused(action string, err error) {
	reason := "other"
	var appErr *job.AppError
	if errors.As(err, &appErr) {
		reason = fmt.Sprint(appErr.Code)
	}
	log.Printf("soak: %s refused: %v", action, err)
	if reason != job.ErrInvalidJobState && reason != job.ErrJobNotFound {
		s.problem("%s: %v", action, err)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.refusals[action+"/"+reason]++
}

func (s *soak) actAtRandom(seed uint64, round int, length time.Duration) {
	end := time.Now().Add(length)
	var wg sync.WaitGroup
	for w := range workers {
		wg.Go(func() {
			rnd := rand.New(rand.NewPCG(seed, uint64(round)<<8|uint64(w)))
			for time.Now().Before(end) {
				s.act(rnd)
				time.Sleep(time.Duration(rnd.IntN(120)) * time.Millisecond)
			}
		})
	}
	wg.Wait()
}

func (s *soak) act(rnd *rand.Rand) {
	s.mu.Lock()
	var it *item
	if len(s.items) > 0 {
		it = s.items[rnd.IntN(len(s.items))]
	}
	room := s.alive < maxAlive
	s.mu.Unlock()
	if it == nil || room && rnd.IntN(4) == 0 {
		s.create(rnd)
		return
	}

	choice := rnd.IntN(10)
	if choice == 0 {
		it.Lock()
		defer it.Unlock()
		s.delete(it, "delete unfinished")
		return
	}
	ctx, mgr := context.Background(), s.core.Manager()
	it.RLock()
	defer it.RUnlock()
	if it.gone {
		return
	}
	j, err := mgr.Get(ctx, it.id)
	if err != nil {
		s.problem("download %s has disappeared: %v", it.id, err)
		return
	}
	action, do := "", (func(context.Context, string) (*job.Job, error))(nil)
	switch j.Status {
	case job.StatusQueued, job.StatusDownloading:
		switch {
		case choice < 4:
			action, do = "pause", mgr.Pause
		case choice < 5:
			action, do = "cancel", mgr.Cancel
		}
	case job.StatusPaused:
		if choice < 7 {
			action, do = "resume", mgr.Resume
		}
	case job.StatusFailed:
		action, do = "retry", mgr.Retry
	}
	if do == nil {
		return
	}
	if _, err := do(ctx, it.id); err != nil {
		s.refused(action, err)
		return
	}
	s.count(action)
}

func (s *soak) create(rnd *rand.Rand) {
	f := &remoteFile{kind: kinds[rnd.IntN(len(kinds))], faults: 1 + rnd.IntN(3)}
	switch rnd.IntN(4) {
	case 0:
		f.size = rnd.Int64N(64 << 10) // now and then an empty file
		if rnd.IntN(8) == 0 {
			f.size = 0
		}
	case 1, 2:
		f.size = 1<<20 + rnd.Int64N(8<<20)
	default:
		f.size = 16<<20 + rnd.Int64N(32<<20) // large enough for several connections
	}
	if f.kind == kindSlow {
		f.size = min(f.size, 12<<20)
	}
	s.mu.Lock()
	s.nextID++
	f.id = s.nextID
	s.alive += f.size
	s.mu.Unlock()
	f.name = fmt.Sprintf("file-%d.bin", f.id)
	if rnd.IntN(3) == 0 {
		f.name = "same-name.bin" // so that names collide in the download folder
	}
	path := s.server.add(f)
	created, err := s.core.Manager().Create(context.Background(), s.url+path)
	if err != nil {
		s.problem("adding a download: %v", err)
		return
	}
	s.count("create")
	s.mu.Lock()
	defer s.mu.Unlock()
	s.items = append(s.items, &item{id: created.ID, path: path, file: f})
}

// delete removes the download and its files. The caller holds the lock of the item.
func (s *soak) delete(it *item, why string) {
	if it.gone {
		return
	}
	if err := s.core.Manager().Delete(context.Background(), it.id, job.DeleteJobOptions{DeleteFiles: true}); err != nil {
		s.refused(why, err)
		return
	}
	it.gone = true
	s.server.remove(it.path)
	s.count(why)
	s.mu.Lock()
	defer s.mu.Unlock()
	s.alive -= it.file.size
	for i, other := range s.items {
		if other == it {
			s.items = append(s.items[:i], s.items[i+1:]...)
			break
		}
	}
}

// finishAll brings every download to its end, checks and deletes it, and expects that no file is left.
func (s *soak) finishAll() {
	ctx, mgr := context.Background(), s.core.Manager()
	deadline := time.Now().Add(finishWithin)
	for {
		s.mu.Lock()
		items := append([]*item(nil), s.items...)
		s.mu.Unlock()
		if len(items) == 0 {
			break
		}
		late := time.Now().After(deadline)
		for _, it := range items {
			j, err := mgr.Get(ctx, it.id)
			if err != nil {
				s.problem("download %s has disappeared: %v", it.id, err)
				return
			}
			if late {
				s.problem("stuck: %s", describe(j, it))
				continue
			}
			switch j.Status {
			case job.StatusCompleted:
				err := it.file.matches(func() (io.ReadCloser, error) { return os.Open(j.FinalPath) })
				if err != nil {
					s.problem("wrong file: %s: %v", describe(j, it), err)
					return
				}
				s.count("finished")
				s.delete(it, "delete finished")
			case job.StatusPaused:
				if _, err := mgr.Resume(ctx, it.id); err != nil {
					s.refused("resume", err)
				}
			case job.StatusFailed:
				it.failures++
				s.count("failed")
				log.Printf("soak: failed: %s", describe(j, it))
				if it.failures > maxFailures {
					s.problem("fails again and again: %s", describe(j, it))
					return
				}
				if _, err := mgr.Retry(ctx, it.id); err != nil {
					s.refused("retry", err)
				}
			case job.StatusCancelled: // this is final
				s.delete(it, "delete cancelled")
			}
		}
		if late {
			return
		}
		time.Sleep(100 * time.Millisecond)
	}

	var left []string
	for range 100 { // removing files may take a moment
		if left = s.filesLeft(); len(left) == 0 {
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
	s.problem("%d files left after everything was deleted, for example %s", len(left), left[0])
}

func (s *soak) filesLeft() []string {
	var left []string
	for _, dir := range []string{s.cfg.DownloadDir, filepath.Join(s.cfg.DataDir, "tmp")} { // finished and unfinished ones
		_ = filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
			if err == nil && !d.IsDir() {
				left = append(left, path)
			}
			return nil
		})
	}
	return left
}

func describe(j *job.Job, it *item) string {
	return fmt.Sprintf("%s (%s, %d bytes) is %s with %d of %d bytes, error %q, file %q",
		j.ID, it.file.kind, it.file.size, j.Status, j.CompletedBytes, j.TotalBytes, j.Error, j.FinalPath)
}

// level is what the process holds while nothing is downloaded.
type level struct {
	goroutines, handles int
	heap, database      float64
}

func (s *soak) measure() level {
	if t, ok := http.DefaultTransport.(*http.Transport); ok {
		t.CloseIdleConnections()
	}
	time.Sleep(time.Second)
	runtime.GC()
	runtime.GC()
	var m runtime.MemStats
	runtime.ReadMemStats(&m)
	l := level{goroutines: runtime.NumGoroutine(), handles: openHandles(), heap: float64(m.HeapAlloc) / (1 << 20)}
	for _, suffix := range []string{"", "-wal"} {
		if info, err := os.Stat(filepath.Join(s.root, "downloader.db"+suffix)); err == nil {
			l.database += float64(info.Size()) / (1 << 20)
		}
	}
	return l
}

// checkLevels compares the lowest level of the last rounds with the first round. One high value is normal, because
// connections are kept open for a while; a leak raises all of them.
func (s *soak) checkLevels(levels []level) {
	if len(levels) < 3 {
		return
	}
	first, last := levels[0], levels[len(levels)-1]
	for _, l := range levels[len(levels)-2:] {
		last.goroutines = min(last.goroutines, l.goroutines)
		last.handles = min(last.handles, l.handles)
		last.heap = min(last.heap, l.heap)
		last.database = min(last.database, l.database)
	}
	if last.goroutines > first.goroutines+25 {
		s.problem("goroutines grow from %d to %d", first.goroutines, last.goroutines)
	}
	if last.handles > first.handles+100 {
		s.problem("open handles grow from %d to %d", first.handles, last.handles)
	}
	if last.heap > first.heap+20 {
		s.problem("memory grows from %.1f to %.1f MB", first.heap, last.heap)
	}
	if last.database > first.database+20 {
		s.problem("the database grows from %.1f to %.1f MB", first.database, last.database)
	}
}

func summary(counts map[string]int) string {
	names := make([]string, 0, len(counts))
	for name := range counts {
		names = append(names, name)
	}
	sort.Strings(names)
	for i, name := range names {
		names[i] = fmt.Sprintf("%s %d", name, counts[name])
	}
	return strings.Join(names, ", ")
}
