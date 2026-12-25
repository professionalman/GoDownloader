package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"downloader/internal/browserhost"
	"downloader/internal/job"
	"downloader/internal/networkpolicy"
	"downloader/internal/settings"
	"downloader/internal/updater"
)

func addRequest(kind, address, referrer string) browserhost.Request {
	return browserhost.Request{Version: 1, Type: browserhost.TypeAdd, Kind: kind, URL: address, Referrer: referrer}
}

// The page of a click reaches the server of the file, as in a browser, but no server the download is redirected to.
func TestBrowser_DownloadsLikeAnEnteredLink(t *testing.T) {
	var mu sync.Mutex
	referers := map[string]string{}
	remember := func(r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		referers[r.URL.Path] = r.Header.Get("Referer")
	}
	mirror := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		remember(r)
		_, _ = w.Write([]byte("content"))
	}))
	defer mirror.Close()
	site := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		remember(r)
		if r.URL.Path == "/moved.bin" {
			http.Redirect(w, r, strings.Replace(mirror.URL, "127.0.0.1", "localhost", 1)+"/mirror.bin", http.StatusFound)
			return
		}
		_, _ = w.Write([]byte("content"))
	}))
	defer site.Close()

	root := t.TempDir()
	service := NewDesktopService(startCoreForTest(t, root).App(), root)
	page := site.URL + "/list?id=1"
	for _, name := range []string{"file.bin", "moved.bin"} {
		if resp := service.answerBrowser(addRequest(browserhost.KindLink, site.URL+"/"+name, page)); !resp.OK {
			t.Fatalf("%s: %+v", name, resp)
		}
	}

	deadline := time.Now().Add(time.Minute)
	for {
		jobs, err := service.GetJobs()
		if err != nil || len(jobs) != 2 {
			t.Fatalf("%d downloads, %v", len(jobs), err)
		}
		if jobs[0].Status == job.StatusCompleted && jobs[1].Status == job.StatusCompleted {
			for _, j := range jobs {
				for _, h := range j.NetworkPolicy.HTTPHeaders {
					if h.Name == "Referer" && h.Value != "" {
						t.Errorf("the page is stored readable: %q", h.Value)
					}
				}
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("not finished: %s %q, %s %q", jobs[0].Status, jobs[0].Error, jobs[1].Status, jobs[1].Error)
		}
		time.Sleep(50 * time.Millisecond)
	}
	mu.Lock()
	defer mu.Unlock()
	if referers["/file.bin"] != page || referers["/moved.bin"] != page || referers["/mirror.bin"] != "" {
		t.Fatalf("referers = %v", referers)
	}
}

// A download with headers of its own does not follow the settings any more, so a corrected sign-in would not reach it.
func TestBrowser_KeepsFollowingTheHeadersOfTheSettings(t *testing.T) {
	root := t.TempDir()
	service := NewDesktopService(startCoreForTest(t, root).App(), root)
	var change settings.UpdateSettingsRequest
	if err := json.Unmarshal([]byte(`{"network":{"httpHeaders":[{"name":"X-Token","value":"old"}]}}`), &change); err != nil {
		t.Fatal(err)
	}
	if _, err := service.app.Settings().UpdatePowerSettings(t.Context(), &change); err != nil {
		t.Fatal(err)
	}
	j, err := service.addFromBrowser(addRequest(browserhost.KindLink, "http://127.0.0.1:1/a.bin", "http://127.0.0.1:1/"), string(job.EngineFamilyNativeHTTP))
	if err != nil {
		t.Fatal(err)
	}
	if !j.NetworkPolicy.Inherits(networkpolicy.PartHTTPHeaders) {
		t.Fatalf("own headers: %+v", j.NetworkPolicy.HTTPHeaders)
	}
}

func TestBrowser_Refusals(t *testing.T) {
	root := t.TempDir()
	service := NewDesktopService(startCoreForTest(t, root).App(), root)
	for _, req := range []browserhost.Request{
		addRequest(browserhost.KindPage, "https://example.com/article", ""), // would save the page instead of a video
		addRequest(browserhost.KindLink, "https://example.com/a.torrent", "https://example.com/"),
	} {
		if resp := service.answerBrowser(req); resp.OK || resp.Error == "" || strings.HasPrefix(resp.Error, "[") {
			t.Errorf("%s: %+v", req.URL, resp)
		}
	}
	if jobs, err := service.GetJobs(); err != nil || len(jobs) != 0 {
		t.Fatalf("%d downloads, %v", len(jobs), err)
	}
}

func TestReferrerFor(t *testing.T) {
	for _, c := range []struct{ page, target, want string }{
		{"https://example.com/list?id=1", "https://example.com/a.zip", "https://example.com/list?id=1"},
		{"https://example.com/list?id=1", "https://files.example.com/a.zip", "https://example.com/"},
		{"http://example.com/list", "https://example.com/a.zip", "http://example.com/"},
		{"https://example.com/list", "http://example.com/a.zip", ""},
		{"https://example.com/list", "https://me:secret@example.com/a.zip", "https://example.com/list"},
		{"https://example.com/list", "magnet:?xt=urn:btih:abc", ""},
		{"", "https://example.com/a.zip", ""},
	} {
		if got := referrerFor(c.page, c.target); got != c.want {
			t.Errorf("%s -> %s: %q, want %q", c.page, c.target, got, c.want)
		}
	}
}

// The update helper needs the program file for itself, so a click must not start GoDownloader meanwhile.
func TestUpdateIsBeingInstalled(t *testing.T) {
	root := t.TempDir()
	if updateIsBeingInstalled(root) {
		t.Fatal("without an update")
	}
	updates := filepath.Join(root, "updates")
	plan := filepath.Join(updates, "plan.json")
	if err := os.MkdirAll(updates, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(plan, []byte("{}"), 0o644); err != nil {
		t.Fatal(err)
	}
	if !updateIsBeingInstalled(root) {
		t.Fatal("during an update")
	}
	if updater.MarkHealthy(updates, "1.2.3"); updater.ReadHealth(updates) != "1.2.3" {
		t.Fatal("the updater keeps its plan under another name")
	}
	old := time.Now().Add(-time.Hour)
	if err := os.Chtimes(plan, old, old); err != nil {
		t.Fatal(err)
	}
	if updateIsBeingInstalled(root) {
		t.Fatal("an interrupted update blocks the browser forever")
	}
}
