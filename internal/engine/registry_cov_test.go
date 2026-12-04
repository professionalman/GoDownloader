package engine

import (
	"testing"

	"downloader/internal/job"
)

// stubEngine satisfies job.IEngine for registry bookkeeping tests; no method of it is ever called.
type stubEngine struct {
	job.IEngine
	name string
}

func TestRegistry_RegisterGetAndOverwrite(t *testing.T) {
	r := NewRegistry()

	if eng, ok := r.Get("aria2"); ok || eng != nil {
		t.Fatalf("empty registry Get = (%v, %v), want (nil, false)", eng, ok)
	}

	first := &stubEngine{name: "first"}
	r.Register("aria2", first)
	eng, ok := r.Get("aria2")
	if !ok || eng != first {
		t.Fatalf("Get after Register = (%v, %v), want the registered engine", eng, ok)
	}

	second := &stubEngine{name: "second"}
	r.Register("aria2", second)
	eng, ok = r.Get("aria2")
	if !ok || eng != second {
		t.Fatalf("Register must replace an existing name: got (%v, %v)", eng, ok)
	}

	if _, ok := r.Get("ARIA2"); ok {
		t.Fatal("engine names are case-sensitive keys; ARIA2 must not resolve to aria2")
	}
}

func TestRegistry_DetectTorrentRoutingFollowsRegistration(t *testing.T) {
	r := NewRegistry()
	r.Register("aria2", &stubEngine{name: "aria2"})
	if got := r.Detect("magnet:?xt=urn:btih:abc"); got != "aria2" {
		t.Fatalf("without qbittorrent registered, magnet routes to %q, want aria2 fallback", got)
	}
	r.Register("qbittorrent", &stubEngine{name: "qbittorrent"})
	if got := r.Detect("magnet:?xt=urn:btih:abc"); got != "qbittorrent" {
		t.Fatalf("with qbittorrent registered, magnet routes to %q, want qbittorrent", got)
	}
}

func TestRegistry_DetectUnparseableURLFallsBackToAria2(t *testing.T) {
	r := NewRegistry()
	for _, raw := range []string{
		":no-scheme",               // missing protocol scheme
		"http://[::1",              // unterminated IPv6 host
		"https://example.com/%zz",  // invalid escape
		"http://youtube.com/\x7fv", // control character: must not be classified as media
	} {
		if got := r.Detect(raw); got != "aria2" {
			t.Errorf("Detect(%q) = %q, want aria2 for an unparseable URL", raw, got)
		}
	}
}

func TestRegistry_DetectMediaHostVariants(t *testing.T) {
	r := NewRegistry()
	cases := map[string]string{
		"https://WWW.YOUTUBE.COM/watch?v=x":        "ytdlp", // host match is case-insensitive
		"https://v.redd.it/abc":                    "ytdlp",
		"https://clips.twitch.tv/x":                "ytdlp",
		"https://x.com/user/status/1":              "ytdlp",
		"https://example.com/archive.TAR.GZ":       "aria2",
		"https://cdn.example.com/setup.appimage":   "aria2",
		"https://notx.com/user/status/1":           "aria2",
		"https://youtube.com.evil.example/watch":   "aria2",
		"https://example.com/video.torrent?x=1":    "aria2", // query after .torrent: not a torrent path suffix
		"https://example.com/files/linux.torrent":  "aria2", // .torrent suffix, qbittorrent not registered
		"torrent://C:/Users/someone/file.torrent":  "aria2",
		"magnet:?xt=urn:btih:abc&dn=file.torrent":  "aria2",
		"HTTPS://Example.com/some/other/resource/": "aria2",
	}
	for raw, want := range cases {
		if got := r.Detect(raw); got != want {
			t.Errorf("Detect(%q) = %q, want %q", raw, got, want)
		}
	}
}
