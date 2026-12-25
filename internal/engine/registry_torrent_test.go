package engine

import "testing"

func TestTorrentEngineSelection(t *testing.T) {
	r := NewRegistry()
	r.Register("aria2", nil)
	r.Register("qbittorrent", nil)
	expect := func(what, automatic, inUse string) {
		t.Helper()
		if got := r.AutomaticTorrentEngine(); got != automatic {
			t.Errorf("%s: automatic is %q, want %q", what, got, automatic)
		}
		for _, link := range []string{"magnet:?xt=urn:btih:abc", "torrent://x", "https://example.com/a.torrent"} {
			if got := r.Detect(link); got != inUse {
				t.Errorf("%s: Detect(%q) = %q, want %q", what, link, got, inUse)
			}
		}
	}
	expect("no built-in engine", "qbittorrent", "qbittorrent")
	r.SetTorrentEngine("torrent")
	expect("built-in chosen but missing", "qbittorrent", "qbittorrent")
	r.Register("torrent", nil)
	expect("built-in chosen", "torrent", "torrent")
	r.SetTorrentEngine("")
	expect("new user", "torrent", "torrent")
	r.SetTorrentEngine("qbittorrent")
	expect("qBittorrent chosen", "torrent", "qbittorrent")
	r.SetTorrentEngine("")
	r.SetDefaultTorrentEngine("qbittorrent")
	expect("existing user of qBittorrent", "qbittorrent", "qbittorrent")
	r.SetTorrentEngine("torrent")
	expect("existing user chose built-in", "qbittorrent", "torrent")
}
