package engine

import "testing"

func TestDirectEngineSelection(t *testing.T) {
	r := NewRegistry()
	r.Register("aria2", nil)
	r.Register("ytdlp", nil)
	if got := r.Detect("https://example.com/a.zip"); got != "aria2" {
		t.Fatalf("default %q", got)
	}
	r.SetDirectEngine("native_http") // selected but not registered: falls back to aria2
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
}
