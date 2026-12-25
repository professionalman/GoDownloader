package torrent

import (
	"maps"
	"net"
	"slices"
	"sync"
	"time"

	lib "github.com/anacrolix/torrent"
)

const (
	fewPeers     = 5 // with more connections nobody has to be remembered
	maxRedialGap = 2 * time.Minute
)

// peerMemory keeps the addresses of other people. The library forgets one as soon as its connection ends, and asks a tracker
// again only when the tracker allows it, often after half an hour. A torrent that few people have would wait that long after
// every broken connection.
type peerMemory struct {
	mu    sync.Mutex
	known map[string]lib.PeerInfo

	lonely time.Time // since when nobody is connected; these two are used by the loop only
	gap    time.Duration
}

func (m *peerMemory) add(peers ...lib.PeerInfo) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.known == nil {
		m.known = map[string]lib.PeerInfo{}
	}
	for _, p := range peers {
		if p.Addr != nil && p.Source != lib.PeerSourceIncoming && len(m.known) < 200 {
			m.known[p.Addr.String()] = p
		}
	}
}

// connecting is called by the library for every new connection, while it holds its lock.
func (m *peerMemory) connecting(p *lib.Peer) {
	switch p.RemoteAddr.(type) {
	case *net.TCPAddr, *net.UDPAddr: // from outside: nobody listens at this address
	default:
		m.add(lib.PeerInfo{Addr: p.RemoteAddr})
	}
}

// reconnect tries the known addresses again when a torrent that needs data has lost everybody.
func (m *peerMemory) reconnect(t *lib.Torrent, interval time.Duration) {
	stats := t.Stats()
	if stats.ActivePeers < fewPeers {
		m.add(t.KnownSwarm()...)
	}
	if stats.ActivePeers > 0 {
		m.lonely = time.Time{}
		if stats.ConnectedSeeders > 0 {
			m.gap = 0
		}
		return
	}
	if stats.PendingPeers > 0 || stats.HalfOpenPeers > 0 {
		return
	}
	now := time.Now()
	if m.lonely.IsZero() {
		m.lonely = now
	}
	if m.gap = max(m.gap, 5*interval); now.Sub(m.lonely) < m.gap {
		return
	}
	m.lonely, m.gap = now, min(2*m.gap, maxRedialGap)
	m.mu.Lock()
	peers := slices.Collect(maps.Values(m.known))
	m.mu.Unlock()
	t.AddPeers(peers)
}
