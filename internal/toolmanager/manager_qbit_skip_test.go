package toolmanager

import "testing"

func TestSkipQBittorrentIsNotAProblem(t *testing.T) {
	m := New(t.TempDir(), nil)
	m.SkipQBittorrent()
	info := m.Get(ToolQBittorrent)
	if info == nil || info.Status != StatusNotNeeded || info.Available() {
		t.Fatalf("%+v", info)
	}
}
