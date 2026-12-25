package torrent

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	lib "github.com/anacrolix/torrent"

	"downloader/internal/sysproxy"
)

var errOwnNetwork = errors.New("a torrent must not use addresses in the own network")

const goodbye = 3 * time.Second // for telling the trackers that a torrent stopped

// gate is the way of one running torrent to trackers and web servers. The addresses come from strangers, so it lets none of
// them reach this PC or the user's own network, also not with a redirect or a name that leads there. Only a tracker the user
// added may be there. Everything it opened is closed together with the torrent.
type gate struct {
	conn           connection
	seeds          context.Context
	trackers       context.Context
	stopSeeds      context.CancelFunc
	stopTrackers   context.CancelFunc
	seedTransport  *http.Transport
	trackerMu      sync.Mutex // held during a lookup of names
	trackerNumbers map[string]lookup

	mu      sync.Mutex
	proxies map[string]bool // host:port
	user    map[string]bool // host:port of the trackers the user added
	open    map[net.Conn]context.Context
}

type lookup struct {
	ips   []netip.Addr
	until time.Time
}

func newGate(conn connection, userTrackers []string) *gate {
	g := &gate{conn: conn, proxies: map[string]bool{}, user: map[string]bool{}, open: map[net.Conn]context.Context{}, trackerNumbers: map[string]lookup{}}
	g.seeds, g.stopSeeds = context.WithCancel(context.Background())
	g.trackers, g.stopTrackers = context.WithCancel(context.Background())
	g.seedTransport = &http.Transport{Proxy: g.seedProxy, DialContext: g.dialSeed, MaxConnsPerHost: 10}
	g.allow(userTrackers...)
	return g
}

func (g *gate) apply(cfg *lib.ClientConfig) {
	cfg.WebTransport = g.seedTransport
	cfg.HTTPProxy, cfg.TrackerDialContext, cfg.TrackerListenPacket = g.trackerProxy, g.dialTracker, g.listenPacket
}

// allow lets the torrent use trackers the user added.
func (g *gate) allow(trackers ...string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	for _, address := range trackers {
		if u, err := url.Parse(address); err == nil {
			g.user[hostPort(u)] = true
		}
	}
}

func (g *gate) in(set map[string]bool, address string) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	return set[strings.ToLower(address)]
}

func hostPort(u *url.URL) string {
	port := u.Port()
	if port == "" {
		port = map[string]string{"http": "80", "https": "443", "socks5": "1080", "socks5h": "1080"}[strings.ToLower(u.Scheme)]
	}
	return strings.ToLower(net.JoinHostPort(u.Hostname(), port))
}

func (g *gate) seedProxy(req *http.Request) (*url.URL, error)    { return g.proxy(req, false) }
func (g *gate) trackerProxy(req *http.Request) (*url.URL, error) { return g.proxy(req, true) }

// proxy is asked before every request, also after a redirect.
func (g *gate) proxy(req *http.Request, tracker bool) (*url.URL, error) {
	if !g.conn.local && !isForeign(req.URL.Hostname()) && !(tracker && g.in(g.user, hostPort(req.URL))) {
		return nil, errOwnNetwork
	}
	if g.conn.proxy != nil {
		return g.conn.proxy, nil
	}
	if !g.conn.system {
		return nil, nil
	}
	u, err := sysproxy.Proxy(req)
	if err == nil && u != nil {
		g.mu.Lock()
		g.proxies[hostPort(u)] = true
		g.mu.Unlock()
	}
	return u, err
}

func (g *gate) dialSeed(ctx context.Context, network, address string) (net.Conn, error) {
	return g.dial(ctx, g.seeds, network, address, g.in(g.proxies, address))
}

func (g *gate) dialTracker(ctx context.Context, network, address string) (net.Conn, error) {
	return g.dial(ctx, g.trackers, network, address, g.in(g.proxies, address) || g.in(g.user, address))
}

func (g *gate) dial(ctx, life context.Context, network, address string, allowed bool) (net.Conn, error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	defer context.AfterFunc(life, cancel)()
	d := net.Dialer{Timeout: 20 * time.Second}
	if g.conn.proxy == nil && !g.conn.local && !allowed {
		d.Control = func(_, resolved string, _ syscall.RawConn) error {
			if ip, err := netip.ParseAddrPort(resolved); err != nil || !isPublic(ip.Addr()) {
				return errOwnNetwork
			}
			return nil
		}
	}
	conn, err := d.DialContext(ctx, network, address)
	if err != nil {
		return nil, err
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if life.Err() != nil {
		_ = conn.Close()
		return nil, errStoreClosed
	}
	g.open[conn] = life
	return gateConn{conn, g}, nil
}

type gateConn struct {
	net.Conn
	g *gate
}

func (c gateConn) Close() error {
	c.g.mu.Lock()
	delete(c.g.open, c.Conn)
	c.g.mu.Unlock()
	return c.Conn.Close()
}

func (g *gate) listenPacket(network, address string) (net.PacketConn, error) {
	conn, err := net.ListenPacket(network, address)
	if err != nil {
		return nil, err
	}
	return gatePacketConn{conn, g}, nil
}

type gatePacketConn struct {
	net.PacketConn
	g *gate
}

func (c gatePacketConn) WriteTo(b []byte, to net.Addr) (int, error) {
	if !c.g.conn.local {
		ip, err := netip.ParseAddrPort(to.String())
		if err != nil || !isPublic(ip.Addr()) && !c.g.isUserTracker(ip) {
			return 0, errOwnNetwork
		}
	}
	return c.PacketConn.WriteTo(b, to)
}

// isUserTracker reports whether a tracker the user added has this address. The library looks up the names itself.
func (g *gate) isUserTracker(address netip.AddrPort) bool {
	g.mu.Lock()
	var names []string
	for name := range g.user {
		names = append(names, name)
	}
	g.mu.Unlock()
	g.trackerMu.Lock()
	defer g.trackerMu.Unlock()
	ctx, cancel := context.WithTimeout(g.trackers, 5*time.Second)
	defer cancel()
	var wg sync.WaitGroup
	var found sync.Map
	for _, name := range names { // a list of trackers can be long: all at the same time
		host, port, err := net.SplitHostPort(name)
		if err != nil || port != strconv.Itoa(int(address.Port())) || time.Now().Before(g.trackerNumbers[name].until) {
			continue
		}
		wg.Go(func() {
			ips, _ := net.DefaultResolver.LookupNetIP(ctx, "ip", host)
			found.Store(name, ips)
		})
	}
	wg.Wait()
	found.Range(func(name, ips any) bool {
		g.trackerNumbers[name.(string)] = lookup{ips.([]netip.Addr), time.Now().Add(time.Minute)}
		return true
	})
	for name, known := range g.trackerNumbers {
		if _, port, _ := net.SplitHostPort(name); port != strconv.Itoa(int(address.Port())) {
			continue
		}
		for _, ip := range known.ips {
			if ip.Unmap().WithZone("") == address.Addr().Unmap().WithZone("") {
				return true
			}
		}
	}
	return false
}

// close ends the connections to web servers now, and the ones to trackers after a moment: they still learn that the torrent
// stopped. A private tracker would otherwise count this PC twice after the next start.
func (g *gate) close() {
	g.stopSeeds()
	g.closeConns(g.seeds)
	time.AfterFunc(goodbye, func() {
		g.stopTrackers()
		g.closeConns(g.trackers)
	})
}

func (g *gate) closeConns(life context.Context) {
	g.mu.Lock()
	defer g.mu.Unlock()
	for conn, of := range g.open {
		if of == life {
			_ = conn.Close()
			delete(g.open, conn)
		}
	}
}

// isForeign reports whether a host is not known to be this PC or in the user's own network.
func isForeign(host string) bool {
	host = strings.ToLower(strings.TrimSuffix(host, "."))
	if ip, err := netip.ParseAddr(host); err == nil {
		return isPublic(ip)
	}
	if !strings.Contains(host, ".") {
		return false
	}
	for _, own := range []string{".localhost", ".local", ".lan", ".internal", ".home.arpa"} {
		if strings.HasSuffix(host, own) {
			return false
		}
	}
	// Forms like 127.1 or 0x7f.1 are addresses for some programs.
	last := host[strings.LastIndex(host, ".")+1:]
	return strings.Trim(last, "0123456789") != "" && !strings.HasPrefix(last, "0x")
}

var sharedRange = netip.MustParsePrefix("100.64.0.0/10") // between a provider and its customers, and in some VPNs

func isPublic(ip netip.Addr) bool {
	ip = ip.Unmap()
	return ip.IsGlobalUnicast() && !ip.IsPrivate() && !sharedRange.Contains(ip) && !isOwn(ip)
}

var own struct {
	sync.Mutex
	networks []netip.Prefix
	until    time.Time
}

// isOwn reports whether a public address is one of this PC or, with IPv6, of a device next to it. Those have public addresses
// too, and the router protects them only from outside.
func isOwn(ip netip.Addr) bool {
	own.Lock()
	defer own.Unlock()
	if time.Now().After(own.until) {
		own.networks = nil
		addresses, _ := net.InterfaceAddrs()
		for _, a := range addresses {
			prefix, err := netip.ParsePrefix(a.String())
			if err != nil {
				continue
			}
			address := prefix.Addr().Unmap()
			if address.Is4() || prefix.Bits() < 48 { // some VPNs use large ranges as their network
				prefix = netip.PrefixFrom(address, address.BitLen())
			}
			own.networks = append(own.networks, prefix.Masked())
		}
		own.until = time.Now().Add(10 * time.Second)
	}
	for _, network := range own.networks {
		if network.Contains(ip) {
			return true
		}
	}
	return false
}
