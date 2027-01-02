package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"downloader/internal/browserhost"
	"downloader/internal/hours"
	"downloader/internal/job"
	"downloader/internal/settings"
)

// takeoverSite is a server with a file and with everything that can come instead of it.
type takeoverSite struct {
	*httptest.Server
	content []byte
	slow    chan struct{} // /slow.bin answers when it is closed

	mu   sync.Mutex
	seen []*http.Request
}

func newTakeoverSite(t *testing.T) *takeoverSite {
	s := &takeoverSite{content: []byte(strings.Repeat("content ", 8<<10)), slow: make(chan struct{})}
	file := func(w http.ResponseWriter, r *http.Request) {
		http.ServeContent(w, r, "", time.Unix(1_700_000_000, 0), strings.NewReader(string(s.content)))
	}
	signIn := func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		w.Header().Set("Content-Length", strconv.Itoa(len(s.content)))
		_, _ = w.Write([]byte("<!doctype html><html>" + strings.Repeat(" ", len(s.content)-28) + "</html>"))
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/file.bin", file)
	mux.HandleFunc("/sign-in", signIn)
	mux.HandleFunc("/moved", func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, "/file.bin", http.StatusFound) })
	mux.HandleFunc("/cookies", func(w http.ResponseWriter, r *http.Request) {
		if _, err := r.Cookie("session"); err != nil {
			http.Redirect(w, r, "/sign-in", http.StatusFound)
			return
		}
		http.Redirect(w, r, "/file.bin", http.StatusFound)
	})
	mux.HandleFunc("/401", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusUnauthorized) })
	mux.HandleFunc("/403", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusForbidden) })
	mux.HandleFunc("/unknown.bin", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write(s.content[:100])
		w.(http.Flusher).Flush()
		_, _ = w.Write(s.content[100:])
	})
	mux.HandleFunc("/held.bin", func(w http.ResponseWriter, r *http.Request) { // begins at once, but loads slowly
		if r.Header.Get("Range") == "bytes=0-0" {
			file(w, r)
			return
		}
		w.Header().Set("Content-Length", strconv.Itoa(len(s.content)))
		_, _ = w.Write(s.content[:100])
		w.(http.Flusher).Flush()
		select {
		case <-s.slow:
			_, _ = w.Write(s.content[100:])
		case <-r.Context().Done():
		}
	})
	mux.HandleFunc("/once.bin", func(w http.ResponseWriter, r *http.Request) { // the question uses it up
		if r.Header.Get("Range") == "bytes=0-0" {
			file(w, r)
			return
		}
		w.WriteHeader(http.StatusGone)
	})
	mux.HandleFunc("/other.bin", func(w http.ResponseWriter, r *http.Request) { // the download gets another file
		if r.Header.Get("Range") == "bytes=0-0" {
			file(w, r)
			return
		}
		_, _ = w.Write([]byte("something else"))
	})
	mux.HandleFunc("/slow.bin", func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-s.slow:
			file(w, r)
		case <-r.Context().Done():
		}
	})
	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		s.seen = append(s.seen, r.Clone(context.Background()))
		s.mu.Unlock()
		mux.ServeHTTP(w, r)
	}))
	t.Cleanup(s.Close)
	return s
}

func (s *takeoverSite) requests() []*http.Request {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.seen
}

func (s *takeoverSite) offer(id, path string) browserhost.Request {
	return browserhost.Request{
		Version: 1, Type: browserhost.TypeTake, Kind: browserhost.KindMedia, ID: id, URL: s.URL + path,
		Referrer: s.URL + "/list?id=1", Size: int64(len(s.content)), Until: time.Now().Add(20 * time.Second).UnixMilli(),
	}
}

func jobsOf(t *testing.T, service *DesktopService) []job.Job {
	t.Helper()
	jobs, err := service.app.Manager().List(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	return jobs
}

func waitCompleted(t *testing.T, service *DesktopService, id string) *job.Job {
	t.Helper()
	for deadline := time.Now().Add(time.Minute); ; time.Sleep(20 * time.Millisecond) {
		j, err := service.app.Manager().Get(t.Context(), id)
		if err != nil {
			t.Fatal(err)
		}
		if j.Status == job.StatusCompleted {
			return j
		}
		if time.Now().After(deadline) {
			t.Fatalf("not finished: %s %q", j.Status, j.Error)
		}
	}
}

func changeNetwork(t *testing.T, service *DesktopService, network string) {
	t.Helper()
	var change settings.UpdateSettingsRequest
	if err := json.Unmarshal([]byte(`{"network":`+network+`}`), &change); err != nil {
		t.Fatal(err)
	}
	if _, err := service.app.Settings().UpdatePowerSettings(t.Context(), &change); err != nil {
		t.Fatal(err)
	}
}

func TestTakeover_TakesTheSameFile(t *testing.T) {
	site := newTakeoverSite(t)
	root := t.TempDir()
	service := NewDesktopService(startCoreForTest(t, root).App(), root)
	changeNetwork(t, service, `{"userAgent":"Own/1.0","httpHeaders":[{"name":"X-Source","value":"own"}]}`)
	offer := site.offer("1", "/moved")
	offer.FinalURL = site.URL + "/file.bin"
	if resp := service.answerBrowser(t.Context(), offer); !resp.OK {
		t.Fatalf("%+v", resp)
	}
	jobs := jobsOf(t, service)
	if len(jobs) != 1 || jobs[0].Source != offer.URL {
		t.Fatalf("downloads = %+v", jobs)
	}
	j := waitCompleted(t, service, jobs[0].ID)
	if got, err := os.ReadFile(j.FinalPath); err != nil || string(got) != string(site.content) {
		t.Fatalf("%d bytes, %v", len(got), err)
	}
	// The question looks like the download: with the headers of the settings and the page.
	for i, r := range site.requests() {
		if r.Header.Get("User-Agent") != "Own/1.0" || r.Header.Get("X-Source") != "own" || r.Header.Get("Referer") != offer.Referrer {
			t.Errorf("request %d: %v", i, r.Header)
		}
	}
	if first := site.requests()[0]; first.URL.Path != "/moved" || first.Header.Get("Range") != "bytes=0-0" {
		t.Errorf("asked %s for %q", first.URL, first.Header.Get("Range"))
	}
}

func TestTakeover_LeavesTheRestToTheBrowser(t *testing.T) {
	site := newTakeoverSite(t)
	root := t.TempDir()
	service := NewDesktopService(startCoreForTest(t, root).App(), root)
	offers := map[string]browserhost.Request{}
	for _, path := range []string{"/sign-in", "/cookies", "/401", "/403", "/unknown.bin", "/missing"} {
		offers[path] = site.offer(path, path)
	}
	other := site.offer("size", "/file.bin")
	other.Size++
	offers["another size"] = other
	late := site.offer("late", "/file.bin")
	late.Until = time.Now().Add(-time.Second).UnixMilli()
	offers["too late"] = late
	slow := site.offer("slow", "/slow.bin")
	slow.Until = time.Now().Add(300 * time.Millisecond).UnixMilli()
	offers["a slow server"] = slow
	video := site.offer("video", "/file.bin")
	video.URL = "https://www.youtube.com/watch?v=1"
	offers["a video site"] = video
	torrent := site.offer("torrent", "/file.torrent")
	offers["a torrent"] = torrent
	for name, offer := range offers {
		if resp := service.answerBrowser(t.Context(), offer); resp.OK {
			t.Errorf("%s: %+v", name, resp)
		}
	}
	quitting, cancel := context.WithCancel(t.Context())
	cancel()
	if resp := service.answerBrowser(quitting, site.offer("quit", "/file.bin")); resp.OK {
		t.Errorf("while quitting: %+v", resp)
	}

	// Outside of the download times it would wait for hours.
	now := time.Now()
	closed := hours.Hours{Enabled: true, From: now.Add(2 * time.Hour).Format("15:04"), To: now.Add(3 * time.Hour).Format("15:04"), Days: []int{0, 1, 2, 3, 4, 5, 6}}
	if _, err := service.app.Settings().UpdateDownloadHours(t.Context(), closed); err != nil {
		t.Fatal(err)
	}
	if resp := service.answerBrowser(t.Context(), site.offer("hours", "/file.bin")); resp.OK {
		t.Errorf("outside of the download times: %+v", resp)
	}
	if got := service.app.Manager().TakeoverObstacle(t.Context()); got != job.ObstacleDownloadTimes {
		t.Errorf("Settings > Browser says %q", got)
	}
	if jobs := jobsOf(t, service); len(jobs) != 0 {
		t.Fatalf("downloads = %+v", jobs)
	}
}

// A web page can begin a download without a click. It must not get the secrets of the settings that way.
func TestTakeover_KeepsSecretHeaders(t *testing.T) {
	for _, headers := range []string{
		`[{"name":"X-Token","value":"secret","sensitive":true}]`,
		`[{"name":"Authorization","value":"Bearer secret"}]`,
		`[{"name":"Cookie","value":"a=secret"}]`,
	} {
		site := newTakeoverSite(t)
		root := t.TempDir()
		service := NewDesktopService(startCoreForTest(t, root).App(), root)
		changeNetwork(t, service, `{"httpHeaders":`+headers+`}`)
		if resp := service.answerBrowser(t.Context(), site.offer("1", "/file.bin")); resp.OK {
			t.Errorf("%s: %+v", headers, resp)
		}
		if requests := site.requests(); len(requests) != 0 {
			t.Errorf("%s: the server got %v", headers, requests[0].Header)
		}
		if got := service.app.Manager().TakeoverObstacle(t.Context()); got != job.ObstacleSecretHeader {
			t.Errorf("%s: Settings > Browser says %q", headers, got)
		}
		changeNetwork(t, service, `{"httpHeaders":[{"name":"X-Plain","value":"1"}]}`)
		if got := service.app.Manager().TakeoverObstacle(t.Context()); got != "" {
			t.Errorf("a header that is not secret: %q", got)
		}
	}
}

// What would stop the download at its start must keep it in the browser.
func TestTakeover_ChecksTheDriveLikeTheStart(t *testing.T) {
	site := newTakeoverSite(t)
	root := t.TempDir()
	service := NewDesktopService(startCoreForTest(t, root).App(), root)
	refused := func(name string) {
		t.Helper()
		if resp := service.answerBrowser(t.Context(), site.offer(name, "/file.bin")); resp.OK || len(jobsOf(t, service)) != 0 {
			t.Errorf("%s: %+v", name, resp)
		}
	}
	reserve := func(bytes int64) {
		t.Helper()
		var change settings.UpdateSettingsRequest
		if err := json.Unmarshal(fmt.Appendf(nil, `{"storage":{"minimumFreeSpaceBytes":%d}}`, bytes), &change); err != nil {
			t.Fatal(err)
		}
		if _, err := service.app.Settings().UpdateStorageSettings(t.Context(), &change); err != nil {
			t.Fatal(err)
		}
	}
	reserve(1 << 60)
	refused("the space that must stay free")

	reserve(0)
	downloads := filepath.Join(root, "downloads")
	if err := os.RemoveAll(downloads); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(downloads, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	refused("a folder that cannot be used")

	if err := os.Remove(downloads); err != nil {
		t.Fatal(err)
	}
	if resp := service.answerBrowser(t.Context(), site.offer("usable", "/file.bin")); !resp.OK {
		t.Fatalf("%+v", resp)
	}
}

// Its address may soon stop working, so a download that would have to wait stays in the browser.
func TestTakeover_OnlyAtOnce(t *testing.T) {
	site := newTakeoverSite(t)
	root := t.TempDir()
	service := NewDesktopService(startCoreForTest(t, root).App(), root)
	governor := service.app.Manager().GetResourceGovernor()
	for _, id := range []string{"a", "b", "c"} {
		if _, err := governor.TryAcquire(id, job.ResourceRequirements{Engine: "native_http"}); err != nil {
			t.Fatal(err)
		}
	}
	offer := func(id string) browserhost.Request {
		offer := site.offer(id, "/cookies")
		offer.FinalURL = site.URL + "/held.bin"
		return offer
	}
	if resp := service.answerBrowser(t.Context(), offer("full")); resp.OK || len(jobsOf(t, service)) != 0 {
		t.Fatalf("no place is free: %+v", resp)
	}
	if resp := service.answerBrowser(t.Context(), site.offer("direct", "/held.bin")); resp.OK || len(jobsOf(t, service)) != 0 {
		t.Fatalf("no place is free for a link without redirects: %+v", resp)
	}

	// One place for several downloads that begin together.
	governor.Release("a")
	var taken atomic.Int32
	var wg sync.WaitGroup
	for i := range 4 {
		wg.Go(func() {
			if service.answerBrowser(t.Context(), offer(strconv.Itoa(i))).OK {
				taken.Add(1)
			}
		})
	}
	wg.Wait()
	if jobs := jobsOf(t, service); taken.Load() != 1 || len(jobs) != 1 {
		t.Fatalf("%d taken, downloads = %+v", taken.Load(), jobs)
	}
}

// Downloads that begin together do not get into each other's way while places are free.
func TestTakeover_SeveralAtOnce(t *testing.T) {
	site := newTakeoverSite(t)
	root := t.TempDir()
	service := NewDesktopService(startCoreForTest(t, root).App(), root)
	var wg sync.WaitGroup
	for i := range job.DefaultGlobalTransferLimit {
		wg.Go(func() {
			if resp := service.answerBrowser(t.Context(), site.offer(strconv.Itoa(i), "/held.bin")); !resp.OK {
				t.Errorf("%d: %+v", i, resp)
			}
		})
	}
	wg.Wait()
	if jobs := jobsOf(t, service); len(jobs) != job.DefaultGlobalTransferLimit {
		t.Fatalf("downloads = %+v", jobs)
	}
}

// The server answers the question but not the download: nothing may be left of it here.
func TestTakeover_TheDownloadItselfIsRefused(t *testing.T) {
	site := newTakeoverSite(t)
	root := t.TempDir()
	service := NewDesktopService(startCoreForTest(t, root).App(), root)
	for _, path := range []string{"/once.bin", "/other.bin"} {
		if resp := service.answerBrowser(t.Context(), site.offer(path, path)); resp.OK {
			t.Errorf("%s: %+v", path, resp)
		}
		if jobs := jobsOf(t, service); len(jobs) != 0 {
			t.Errorf("%s: downloads = %+v", path, jobs)
		}
	}
}

// A page can begin a download without a click: it must not replace a file of the user.
func TestTakeover_KeepsTheFilesOfTheUser(t *testing.T) {
	site := newTakeoverSite(t)
	root := t.TempDir()
	service := NewDesktopService(startCoreForTest(t, root).App(), root)
	var change settings.UpdateSettingsRequest
	if err := json.Unmarshal([]byte(`{"storage":{"defaultConflictPolicy":"overwrite"}}`), &change); err != nil {
		t.Fatal(err)
	}
	if _, err := service.app.Settings().UpdateStorageSettings(t.Context(), &change); err != nil {
		t.Fatal(err)
	}
	own := filepath.Join(root, "downloads", "Invoice 1.pdf")
	if err := os.WriteFile(own, []byte("of the user"), 0o600); err != nil {
		t.Fatal(err)
	}
	offer := site.offer("1", "/file.bin")
	offer.Name = "Invoice 1.pdf" // from <a download="Invoice 1.pdf">
	if resp := service.answerBrowser(t.Context(), offer); !resp.OK {
		t.Fatalf("%+v", resp)
	}
	j := waitCompleted(t, service, jobsOf(t, service)[0].ID)
	if name := filepath.Base(j.FinalPath); name == "Invoice 1.pdf" || !strings.HasPrefix(name, "Invoice 1") || filepath.Ext(name) != ".pdf" {
		t.Errorf("saved as %q", name)
	}
	if got, err := os.ReadFile(own); err != nil || string(got) != "of the user" {
		t.Errorf("the file of the user: %q, %v", got, err)
	}
}

// A download that waits for a closed aria2 takes no place from the others.
func TestTakeover_WhileAnotherWaitsForAria2(t *testing.T) {
	site := newTakeoverSite(t)
	rpc := httptest.NewServer(&fakeAria2{})
	defer rpc.Close()
	root := t.TempDir()
	cfg := coreTestConfig(t, root)
	cfg.Aria2RPCURL = rpc.URL + "/jsonrpc"
	core, err := startDesktopCore(cfg, filepath.Join(root, "downloader.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = core.Shutdown(5 * time.Second) })
	service := NewDesktopService(core.App(), root)
	waits, err := core.App().Manager().CreateWithOptions(t.Context(), site.URL+"/file.bin", job.CreateOptions{Engine: "aria2"})
	if err != nil {
		t.Fatal(err)
	}
	for deadline := time.Now().Add(20 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		if j, _ := core.App().Manager().Get(t.Context(), waits.ID); j != nil && strings.HasPrefix(j.Error, "Waiting for aria2") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the download does not wait for aria2")
		}
	}
	if resp := service.answerBrowser(t.Context(), site.offer("1", "/file.bin")); !resp.OK {
		t.Fatalf("%+v", resp)
	}
}

// The clicked address needs the cookies of the browser, the one it leads to does not.
func TestTakeover_UsesTheLastAddressWhenTheFirstNeedsCookies(t *testing.T) {
	site := newTakeoverSite(t)
	root := t.TempDir()
	service := NewDesktopService(startCoreForTest(t, root).App(), root)
	offer := site.offer("1", "/cookies")
	offer.FinalURL = site.URL + "/file.bin"
	if resp := service.answerBrowser(t.Context(), offer); !resp.OK {
		t.Fatalf("%+v", resp)
	}
	if jobs := jobsOf(t, service); len(jobs) != 1 || jobs[0].Source != offer.FinalURL {
		t.Fatalf("downloads = %+v", jobs)
	}
}

func TestTakeover_TheSameMessageTwice(t *testing.T) {
	site := newTakeoverSite(t)
	root := t.TempDir()
	service := NewDesktopService(startCoreForTest(t, root).App(), root)
	var wg sync.WaitGroup
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if resp := service.answerBrowser(t.Context(), site.offer("1", "/slow.bin")); !resp.OK {
				t.Errorf("%+v", resp)
			}
		}()
	}
	time.Sleep(100 * time.Millisecond)
	close(site.slow)
	wg.Wait()
	if jobs := jobsOf(t, service); len(jobs) != 1 {
		t.Fatalf("%d downloads", len(jobs))
	}
}

// The browser did not get the answer and keeps its download: GoDownloader must not have it too.
func TestTakeover_GivenBack(t *testing.T) {
	site := newTakeoverSite(t)
	root := t.TempDir()
	service := NewDesktopService(startCoreForTest(t, root).App(), root)
	drop := func(id string) {
		t.Helper()
		if resp := service.answerBrowser(t.Context(), browserhost.Request{Version: 1, Type: browserhost.TypeDrop, ID: id}); !resp.OK {
			t.Fatalf("%+v", resp)
		}
		if jobs := jobsOf(t, service); len(jobs) != 0 {
			t.Fatalf("%s: downloads = %+v", id, jobs)
		}
	}
	refused := func(id, path string) {
		t.Helper()
		if resp := service.answerBrowser(t.Context(), site.offer(id, path)); resp.OK {
			t.Fatalf("%s is taken again", id)
		}
	}

	if resp := service.answerBrowser(t.Context(), site.offer("running", "/file.bin")); !resp.OK {
		t.Fatalf("%+v", resp)
	}
	drop("running")
	refused("running", "/file.bin")

	if resp := service.answerBrowser(t.Context(), site.offer("finished", "/file.bin")); !resp.OK {
		t.Fatalf("%+v", resp)
	}
	j := waitCompleted(t, service, jobsOf(t, service)[0].ID)
	drop("finished")
	if _, err := os.Stat(j.FinalPath); !os.IsNotExist(err) {
		t.Errorf("the file is still there: %v", err)
	}

	// While GoDownloader still asks the server, and before the offer has arrived.
	answered := make(chan browserhost.Response, 1)
	go func() { answered <- service.answerBrowser(context.Background(), site.offer("asking", "/slow.bin")) }()
	for known := false; !known; time.Sleep(5 * time.Millisecond) {
		service.mu.Lock()
		known = service.takeovers["asking"] != nil
		service.mu.Unlock()
	}
	drop("asking")
	if resp := <-answered; resp.OK {
		t.Errorf("%+v", resp)
	}
	drop("early")
	refused("early", "/file.bin")
	if jobs := jobsOf(t, service); len(jobs) != 0 {
		t.Fatalf("downloads = %+v", jobs)
	}
}

func TestTakeover_WithAria2(t *testing.T) {
	site := newTakeoverSite(t)
	task := map[string]any{"gid": "1", "status": "active", "totalLength": strconv.Itoa(len(site.content)), "completedLength": "1", "files": []any{}}
	fake := &fakeAria2{task: task}
	rpc := httptest.NewServer(fake)
	defer rpc.Close()
	root := t.TempDir()
	cfg := coreTestConfig(t, root)
	cfg.Aria2RPCURL, cfg.DirectEngine = rpc.URL+"/jsonrpc", "aria2"
	core, err := startDesktopCore(cfg, filepath.Join(root, "downloader.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = core.Shutdown(5 * time.Second) })
	service := NewDesktopService(core.App(), root)
	if resp := service.answerBrowser(t.Context(), site.offer("1", "/file.bin")); resp.OK || len(jobsOf(t, service)) != 0 {
		t.Fatalf("aria2 is closed: %+v", resp)
	}
	if got := core.App().Manager().TakeoverObstacle(t.Context()); got != job.ObstacleAria2Closed {
		t.Errorf("Settings > Browser says %q", got)
	}
	fake.up.Store(true)
	offer := site.offer("2", "/file.bin")
	offer.Name = "Invoice.pdf"
	if resp := service.answerBrowser(t.Context(), offer); !resp.OK {
		t.Fatalf("aria2 is running: %+v", resp)
	}
	if got := fake.adds[0]; !strings.Contains(got, `"out":"Invoice.pdf"`) {
		t.Errorf("aria2 got %s", got)
	}
	if jobs := jobsOf(t, service); len(jobs) != 1 || jobs[0].Engine != "aria2" {
		t.Fatalf("downloads = %+v", jobs)
	}
	for _, r := range site.requests() {
		if r.Header.Get("Referer") != "" {
			t.Errorf("aria2 does not send the page, but the question did: %q", r.Header.Get("Referer"))
		}
	}
	changeNetwork(t, service, `{"proxy":{"mode":"custom","protocol":"socks5","host":"127.0.0.1","port":1080}}`)
	if got := core.App().Manager().TakeoverObstacle(t.Context()); got != job.ObstacleAria2Proxy {
		t.Errorf("Settings > Browser says %q", got)
	}
}

// The question comes from the built-in engine. The server can refuse the same link to aria2.
func TestTakeover_TheServerRefusesAria2(t *testing.T) {
	site := newTakeoverSite(t)
	fake := &fakeAria2{task: map[string]any{"gid": "1", "status": "error", "errorCode": "22", "errorMessage": "The response status is not successful. status=403",
		"totalLength": "0", "completedLength": "0", "files": []any{}}}
	fake.up.Store(true)
	rpc := httptest.NewServer(fake)
	defer rpc.Close()
	root := t.TempDir()
	cfg := coreTestConfig(t, root)
	cfg.Aria2RPCURL, cfg.DirectEngine = rpc.URL+"/jsonrpc", "aria2"
	core, err := startDesktopCore(cfg, filepath.Join(root, "downloader.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = core.Shutdown(5 * time.Second) })
	service := NewDesktopService(core.App(), root)
	if resp := service.answerBrowser(t.Context(), site.offer("1", "/file.bin")); resp.OK || len(jobsOf(t, service)) != 0 {
		t.Fatalf("%+v", resp)
	}
}

// A page with the size of the file must really have it, or the test for the sign-in page would only test the size.
func TestTakeoverSite(t *testing.T) {
	site := newTakeoverSite(t)
	resp, err := http.Get(site.URL + "/sign-in")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if got := fmt.Sprint(resp.ContentLength); got != strconv.Itoa(len(site.content)) {
		t.Fatalf("the page has %s bytes, the file %d", got, len(site.content))
	}
}
