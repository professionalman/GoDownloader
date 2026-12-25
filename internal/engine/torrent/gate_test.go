package torrent

import (
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"sync/atomic"
	"testing"
)

func TestOwnNetwork(t *testing.T) {
	for _, host := range []string{
		"127.0.0.1", "::1", "10.1.2.3", "192.168.1.1", "172.16.0.1", "169.254.169.254", "100.64.0.1", "::ffff:127.0.0.1", "fe80::1", "fd00::1",
		"0.0.0.0", "224.0.0.1", "localhost", "LOCALHOST.", "router", "nas.local", "a.localhost", "nas.lan", "x.home.arpa", "x.internal", "127.1", "0x7f.0x1", "",
	} {
		if isForeign(host) {
			t.Errorf("%q is in the own network", host)
		}
	}
	for _, host := range []string{"8.8.8.8", "2001:4860:4860::8888", "tracker.example", "a.b.example."} {
		if !isForeign(host) {
			t.Errorf("%q is not in the own network", host)
		}
	}
}

// The addresses in a torrent come from strangers. A redirect or a name must not lead to a service on this PC.
func TestGateKeepsStrangersOut(t *testing.T) {
	var hits atomic.Int32
	service := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { hits.Add(1) }))
	defer service.Close()
	tracker := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/redirect" {
			http.Redirect(w, r, service.URL, http.StatusFound)
		}
	}))
	defer tracker.Close()

	g := newGate(connection{}, []string{tracker.URL + "/announce"})
	defer g.close()
	trackers := &http.Client{Transport: &http.Transport{Proxy: g.trackerProxy, DialContext: g.dialTracker}}
	seeds := &http.Client{Transport: g.seedTransport}
	get := func(client *http.Client, address string) error {
		res, err := client.Get(address)
		if err == nil {
			_, _ = io.Copy(io.Discard, res.Body)
			res.Body.Close()
		}
		return err
	}
	must(t, get(trackers, tracker.URL+"/announce")) // the user added this one
	for _, address := range []string{service.URL, tracker.URL + "/redirect", strings.Replace(service.URL, "127.0.0.1", "localhost", 1)} {
		if err := get(trackers, address); !errors.Is(err, errOwnNetwork) {
			t.Errorf("%s: %v", address, err)
		}
	}
	if err := get(seeds, tracker.URL+"/announce"); !errors.Is(err, errOwnNetwork) {
		t.Errorf("a web server in the torrent leads to a tracker of the user: %v", err)
	}
	g.proxies[strings.TrimPrefix(service.URL, "http://")] = true
	if err := get(seeds, service.URL); !errors.Is(err, errOwnNetwork) {
		t.Errorf("a web server in the torrent leads to the proxy itself: %v", err)
	}
	// A name in the internet can have an address in the own network. The dialer sees the address.
	if _, err := g.dialTracker(ctx, "tcp", strings.Replace(strings.TrimPrefix(service.URL, "http://"), "127.0.0.1", "localhost", 1)); !errors.Is(err, errOwnNetwork) {
		t.Errorf("a name that leads to this PC: %v", err)
	}
	if hits.Load() != 0 {
		t.Errorf("the service was called %d times", hits.Load())
	}

	udp, err := g.listenPacket("udp", "127.0.0.1:0")
	must(t, err)
	defer udp.Close()
	if _, err := udp.WriteTo([]byte("x"), udp.LocalAddr()); !errors.Is(err, errOwnNetwork) {
		t.Errorf("udp: %v", err)
	}
	g.allow("udp://" + strings.Replace(udp.LocalAddr().String(), "127.0.0.1", "localhost", 1) + "/announce")
	if _, err := udp.WriteTo([]byte("x"), udp.LocalAddr()); err != nil {
		t.Errorf("a tracker the user added with its name: %v", err)
	}
}

func TestOwnPublicAddress(t *testing.T) {
	addresses, err := net.InterfaceAddrs()
	must(t, err)
	for _, a := range addresses {
		if prefix, err := netip.ParsePrefix(a.String()); err == nil && isPublic(prefix.Addr()) {
			t.Errorf("an address of this PC counts as foreign")
		}
	}
}

func TestGateClosesItsConnections(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	must(t, err)
	defer l.Close()
	g := newGate(connection{local: true}, nil)
	conn, err := g.dialSeed(ctx, "tcp", l.Addr().String())
	must(t, err)
	tracker, err := g.dialTracker(ctx, "tcp", l.Addr().String())
	must(t, err)
	g.close()
	if _, err := tracker.Write([]byte("x")); err != nil {
		t.Errorf("no time to say goodbye to the tracker: %v", err)
	}
	if _, err := conn.Write([]byte("x")); err == nil {
		t.Error("the connection is still open")
	}
	if _, err := g.dialSeed(ctx, "tcp", l.Addr().String()); err == nil {
		t.Error("a stopped torrent connected")
	}
	eventually(t, "the tracker is disconnected", func() bool { _, err := tracker.Write([]byte("x")); return err != nil })
	if _, err := g.dialTracker(ctx, "tcp", l.Addr().String()); err == nil {
		t.Error("a stopped torrent connected to a tracker")
	}
}

func TestPeerAddresses(t *testing.T) {
	got := peerAddresses([]string{"1.2.3.4:5", "[::1]:5", "a.example:443 HTTP/1.1\r\nHost: x\r\n\r\n:1", "a.example", ":5", "b.example:6"})
	if strings.Join(got, " ") != "1.2.3.4:5 [::1]:5 b.example:6" {
		t.Errorf("got %q", got)
	}
}
