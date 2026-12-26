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
	manyPeers    = 200
	maxRedialGap = 2 * time.Minute
)

// peerMemory keeps the addresses of other people. The library forgets one as soon as its connection ends, and asks a tracker
// again only when the tracker allows it, often after half an hour. A torrent that few people have would wait that long after
// every broken connection.
type peerMemory struct {
	mu     sync.Mutex
	worked map[string]lib.PeerInfo // this PC was connected to them
	heard  map[string]lib.PeerInfo // nobody knows whether they answer

	received int64     // these are used by the loop only
	idle     time.Time // since when nothing arrives
	gap      time.Duration
}

func remember(m *map[string]lib.PeerInfo, peers ...lib.PeerInfo) {
	if *m == nil {
		*m = map[string]lib.PeerInfo{}
	}
	for _, p := range peers {
		if p.Addr == nil || p.Source == lib.PeerSourceIncoming {
			continue
		}
		key := p.Addr.String()
		if _, known := (*m)[key]; !known && len(*m) >= manyPeers {
			for old := range *m { // any one
				delete(*m, old)
				break
			}
		}
		(*m)[key] = p
	}
}

// connecting is called by the library for every new connection, while it holds its lock.
func (m *peerMemory) connecting(p *lib.Peer) {
	switch p.RemoteAddr.(type) {
	case *net.TCPAddr, *net.UDPAddr: // from outside: nobody listens at this address
	default:
		m.mu.Lock()
		defer m.mu.Unlock()
		remember(&m.worked, lib.PeerInfo{Addr: p.RemoteAddr})
	}
}

// reconnect tries the known addresses again when a torrent that needs data gets none, because it lost everybody or because
// the few who are left do not have it.
func (m *peerMemory) reconnect(t *lib.Torrent, interval time.Duration) {
	stats := t.Stats()
	if stats.ActivePeers >= fewPeers {
		m.idle = time.Time{}
		return
	}
	swarm := t.KnownSwarm()
	m.mu.Lock()
	remember(&m.heard, swarm...)
	m.mu.Unlock()

	received := stats.BytesReadUsefulData.Int64()
	if stats.ConnectedSeeders > 0 || received != m.received {
		m.received, m.idle = received, time.Time{}
		if stats.ConnectedSeeders > 0 {
			m.gap = 0
		}
		return
	}
	if stats.PendingPeers > 0 || stats.HalfOpenPeers > 0 {
		return
	}
	now := time.Now()
	if m.idle.IsZero() {
		m.idle = now
	}
	if m.gap = max(m.gap, 5*interval); now.Sub(m.idle) < m.gap {
		return
	}
	m.idle, m.gap = now, min(2*m.gap, maxRedialGap)
	m.mu.Lock()
	peers := slices.AppendSeq(slices.Collect(maps.Values(m.worked)), maps.Values(m.heard)) // the library dials in this order
	m.mu.Unlock()
	t.AddPeers(peers)
}
