package torrent

import (
	"bufio"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	lib "github.com/anacrolix/torrent"
	"golang.org/x/net/proxy"
	"golang.org/x/time/rate"

	"downloader/internal/buildinfo"
	"downloader/internal/networkpolicy"
)

const burst = 256 << 10 // more than the library reads at once

// connection is how a torrent reaches the internet: directly, or with everything through one proxy.
type connection struct {
	proxy  *url.URL // nil: direct
	system bool     // trackers and web seeds through the proxy of Windows
	local  bool     // tests stay on this PC
}

func connectionFor(policy *networkpolicy.RuntimePolicy) (connection, error) {
	if policy == nil {
		return connection{}, errors.New("the network settings of this torrent are not known yet")
	}
	p := policy.Policy.Proxy
	switch p.Mode {
	case networkpolicy.ProxyModeDisabled:
		return connection{}, nil
	case networkpolicy.ProxyModeCustom:
		if p.Host == "" || p.Port <= 0 {
			return connection{}, errors.New("the proxy needs a host and a port. Check Settings > Network")
		}
		scheme := p.Protocol
		if scheme == "" {
			scheme = networkpolicy.ProxyProtocolHTTP
		}
		if scheme != networkpolicy.ProxyProtocolHTTP && scheme != networkpolicy.ProxyProtocolSOCKS5 {
			return connection{}, fmt.Errorf("torrents support only HTTP and SOCKS5 proxies, not %s", scheme)
		}
		u := &url.URL{Scheme: string(scheme), Host: p.Address()}
		if p.Username != "" {
			u.User = url.UserPassword(p.Username, policy.ProxyPassword)
		}
		return connection{proxy: u}, nil
	default:
		return connection{system: true}, nil
	}
}

func (c connection) same(other connection) bool {
	if (c.proxy == nil) != (other.proxy == nil) || c.system != other.system {
		return false
	}
	return c.proxy == nil || c.proxy.String() == other.proxy.String()
}

// config is for a client that serves one torrent only: every torrent has its own limits and its own proxy.
func (c connection) config(private bool, down, up *rate.Limiter) *lib.ClientConfig {
	cfg := lib.NewDefaultClientConfig()
	cfg.ListenPort = 0
	cfg.Seed = true
	cfg.DefaultStorage = nothing{} // every torrent brings its own; the library would open one in the current folder
	cfg.DownloadRateLimiter, cfg.UploadRateLimiter = down, up
	cfg.DisableWebtorrent = true                // connects to more servers, which most torrents do not need
	cfg.NoDefaultPortForwarding = true          // does not change the settings of the router
	cfg.Slogger = slog.New(slog.DiscardHandler) // it would write the addresses of other people to the log
	cfg.HTTPUserAgent = "GoDownloader/" + buildinfo.Version
	cfg.ExtendedHandshakeClientVersion = "GoDownloader " + buildinfo.Version
	if private {
		// The tracker of a private torrent decides who takes part. The library does not look at the mark.
		cfg.NoDHT, cfg.DisablePEX = true, true
	}
	if c.proxy != nil {
		// Nothing may go around the proxy: it would show the address the user hides. UDP cannot use it, also not for
		// trackers (see trackers), and nobody can connect to this PC through it.
		cfg.NoDHT, cfg.DisableUTP, cfg.DisableTCP = true, true, true
		cfg.AcceptPeerConnections, cfg.DialForPeerConns = false, false
	}
	return cfg
}

// open creates the client.
func (c connection) open(cfg *lib.ClientConfig) (*lib.Client, error) {
	var cl *lib.Client
	var err error
	for attempt := range 5 { // the port Windows chooses for TCP can be taken for UDP
		try := *cfg
		try.DisableIPv6 = cfg.DisableIPv6 || attempt >= 3 // it can be switched off on the PC
		if cl, err = lib.NewClient(&try); err == nil {
			break
		}
	}
	if err != nil {
		return nil, fmt.Errorf("the torrent engine cannot use the network: %w", err)
	}
	if c.proxy != nil {
		cl.AddListener(unreachable{}) // before any torrent is added: trackers are told its port
		cl.AddDialer(lib.NetworkDialer{Network: "tcp", Dialer: proxyDialer{c.proxy}})
	}
	return cl, nil
}

// trackers leaves out the addresses this connection cannot use. Only a tracker the user added can be in the own network.
func (c connection) trackers(tiers [][]string, byUser bool) [][]string {
	var usable [][]string
	for _, tier := range tiers {
		var urls []string
		for _, tracker := range tier {
			u, err := url.Parse(strings.TrimSpace(tracker))
			if err != nil || u.Hostname() == "" || u.User != nil || strings.ContainsFunc(tracker, unusual) {
				continue
			}
			if !byUser && !c.local && !isForeign(u.Hostname()) {
				continue
			}
			switch strings.ToLower(u.Scheme) {
			case "http", "https":
			case "udp", "udp4", "udp6":
				if c.proxy != nil {
					continue
				}
			default:
				continue
			}
			urls = append(urls, u.String())
		}
		if len(urls) > 0 {
			usable = append(usable, urls)
		}
	}
	return usable
}

// unusual characters in an address have made the library fail.
func unusual(r rune) bool { return r <= ' ' || r > '~' }

// webSeeds leaves out addresses in the user's own network, like trackers does.
func (c connection) webSeeds(addresses []string) []string {
	var usable []string
	for _, address := range addresses {
		u, err := url.Parse(address)
		if err == nil && (u.Scheme == "http" || u.Scheme == "https") && (c.local || isForeign(u.Hostname())) {
			usable = append(usable, address)
		}
	}
	return usable
}

// peerAddresses leaves out what is no address. The text would reach a proxy as it is.
func peerAddresses(addresses []string) []string {
	var usable []string
	for _, address := range addresses {
		if host, _, err := net.SplitHostPort(address); err == nil && host != "" && !strings.ContainsFunc(address, unusual) {
			usable = append(usable, address)
		}
	}
	return usable
}

func setLimit(l *rate.Limiter, bytesPerSecond int64) {
	if bytesPerSecond <= 0 {
		l.SetLimit(rate.Inf)
	} else {
		l.SetLimit(rate.Limit(bytesPerSecond))
	}
}

// unreachable stands for the port nobody can connect to while a proxy is used. Many trackers refuse port 0.
type unreachable struct{}

func (unreachable) Accept() (net.Conn, error) { return nil, net.ErrClosed }
func (unreachable) Addr() net.Addr            { return &net.TCPAddr{IP: net.IPv4zero, Port: 1} }

// proxyDialer connects to other people's PCs through the proxy.
type proxyDialer struct{ proxy *url.URL }

func (d proxyDialer) DialContext(ctx context.Context, network, address string) (net.Conn, error) {
	direct := &net.Dialer{Timeout: 20 * time.Second}
	if d.proxy.Scheme == string(networkpolicy.ProxyProtocolSOCKS5) {
		var auth *proxy.Auth
		if d.proxy.User != nil {
			password, _ := d.proxy.User.Password()
			auth = &proxy.Auth{User: d.proxy.User.Username(), Password: password}
		}
		socks, err := proxy.SOCKS5("tcp", d.proxy.Host, auth, direct)
		if err != nil {
			return nil, err
		}
		return socks.(proxy.ContextDialer).DialContext(ctx, network, address)
	}

	conn, err := direct.DialContext(ctx, "tcp", d.proxy.Host)
	if err != nil {
		return nil, err
	}
	stop := context.AfterFunc(ctx, func() { _ = conn.SetDeadline(time.Unix(1, 0)) })
	reader, err := connect(conn, d.proxy.User, address)
	if !stop() && err == nil {
		err = ctx.Err()
	}
	if err != nil {
		_ = conn.Close()
		return nil, err
	}
	return bufferedConn{conn, reader}, nil
}

func connect(conn net.Conn, user *url.Userinfo, address string) (*bufio.Reader, error) {
	request := "CONNECT " + address + " HTTP/1.1\r\nHost: " + address + "\r\n"
	if user != nil {
		password, _ := user.Password()
		request += "Proxy-Authorization: Basic " +
			base64.StdEncoding.EncodeToString([]byte(user.Username()+":"+password)) + "\r\n"
	}
	if _, err := io.WriteString(conn, request+"\r\n"); err != nil {
		return nil, err
	}
	reader := bufio.NewReader(conn)
	response, err := http.ReadResponse(reader, &http.Request{Method: http.MethodConnect})
	if err != nil {
		return nil, err
	}
	if response.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("the proxy refused the connection (%s)", response.Status)
	}
	return reader, nil
}

// bufferedConn returns first what arrived together with the answer of the proxy.
type bufferedConn struct {
	net.Conn
	reader *bufio.Reader
}

func (c bufferedConn) Read(b []byte) (int, error) { return c.reader.Read(b) }
