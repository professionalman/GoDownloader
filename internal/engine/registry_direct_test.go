package engine

import (
	"sync"
	"testing"
)

func TestDirectEngineSelection(t *testing.T) {
	r := NewRegistry()
	r.Register("aria2", nil)
	r.Register("ytdlp", nil)
	if got := r.Detect("https://example.com/a.zip"); got != "aria2" {
		t.Fatalf("default %q", got)
	}
	r.SetDefaultDirectEngine("native_http") // chosen but not registered: falls back to aria2
	if got := r.DirectEngineName(); got != "aria2" {
		t.Fatalf("unregistered selection %q", got)
	}
	r.Register("native_http", nil)
	for url, want := range map[string]string{
		"https://example.com/a.zip":     "native_http",
		"https://example.com/page":      "native_http",
		"https://www.youtube.com/watch": "ytdlp",
		"magnet:?xt=urn:btih:abc":       "aria2", // no qBittorrent registered: torrent fallback unchanged
		"http://[::1:bad/":              "aria2", // unparsable: unchanged
	} {
		if got := r.Detect(url); got != want {
			t.Errorf("Detect(%q) = %q, want %q", url, got, want)
		}
	}
	// The Settings choice overrides the startup default; "" returns to it.
	r.SetDirectEngine("aria2")
	if got := r.DirectEngineName(); got != "aria2" {
		t.Fatalf("settings override %q", got)
	}
	if got := r.Detect("https://drive.google.com/file/d/1RWyS2BpmLiaiWmlkkk-IvY1wHb-O2AcO/view"); got != "native_http" {
		t.Fatalf("aria2 cannot find the file behind a share link, but gets it: %q", got)
	}
	r.SetDirectEngine("")
	if got := r.DirectEngineName(); got != "native_http" {
		t.Fatalf("back to default %q", got)
	}
	r.SetDefaultDirectEngine("")
	r.SetDirectEngine("bogus") // unavailable explicit choice: aria2, not the default
	if got := r.DirectEngineName(); got != "aria2" {
		t.Fatalf("unavailable choice %q", got)
	}
}

func TestDirectEngineConcurrentChange(t *testing.T) {
	r := NewRegistry()
	r.Register("aria2", nil)
	r.Register("native_http", nil)
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(2)
		go func() {
			defer wg.Done()
			for k := 0; k < 500; k++ {
				r.SetDirectEngine([]string{"", "aria2", "native_http"}[k%3])
			}
		}()
		go func() {
			defer wg.Done()
			for k := 0; k < 500; k++ {
				if n := r.Detect("https://h/x.bin"); n != "aria2" && n != "native_http" {
					t.Errorf("unexpected %q", n)
				}
			}
		}()
	}
	wg.Wait()
}

func TestChosenEngineCountsOnlyForPlainLinks(t *testing.T) {
	r := NewRegistry()
	if got := r.AutomaticDirectEngine(); got != "aria2" {
		t.Fatalf("automatic %q", got)
	}
	for _, name := range []string{"aria2", "ytdlp", "native_http", "torrent"} {
		r.Register(name, nil)
	}
	r.SetDefaultDirectEngine("native_http")
	if got := r.AutomaticDirectEngine(); got != "native_http" {
		t.Fatalf("automatic %q", got)
	}
	for url, want := range map[string]string{
		"https://example.com/a.zip":     "aria2",
		"https://example.com/page":      "aria2",
		"ftp://example.com/a.zip":       "native_http",
		"https://www.youtube.com/watch": "ytdlp",
		"magnet:?xt=urn:btih:abc":       "torrent",
		"https://drive.google.com/file/d/1RWyS2BpmLiaiWmlkkk-IvY1wHb-O2AcO/view": "native_http",
	} {
		if got := r.DetectWith(url, "aria2"); got != want {
			t.Errorf("DetectWith(%q) = %q, want %q", url, got, want)
		}
	}
}
