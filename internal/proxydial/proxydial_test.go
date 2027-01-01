package proxydial

import (
	"bufio"
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"
)

// echo answers every line with the same line.
func echo(t *testing.T) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = l.Close() })
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			go func() { _, _ = io.Copy(c, c); _ = c.Close() }()
		}
	}()
	return l.Addr().String()
}

// tunnels answers CONNECT for the user me with the password secret.
var tunnels = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
	user, password, _ := (&http.Request{Header: http.Header{"Authorization": r.Header["Proxy-Authorization"]}}).BasicAuth()
	if user != "me" || password != "secret" {
		w.WriteHeader(http.StatusProxyAuthRequired)
		return
	}
	target, err := net.Dial("tcp", r.Host)
	if err != nil {
		w.WriteHeader(http.StatusBadGateway)
		return
	}
	client, buffered, _ := w.(http.Hijacker).Hijack()
	// The first bytes can arrive together with the answer of the proxy.
	_, _ = io.WriteString(client, "HTTP/1.1 200 OK\r\n\r\nhello ")
	go func() { _, _ = io.Copy(target, buffered); _ = target.Close() }()
	_, _ = io.Copy(client, target)
	_ = client.Close()
})

func TestHTTPProxies(t *testing.T) {
	target := echo(t)
	plain, secure := httptest.NewServer(tunnels), httptest.NewUnstartedServer(tunnels)
	defer plain.Close()
	secure.Config.ErrorLog = log.New(io.Discard, "", 0)
	secure.StartTLS()
	defer secure.Close()
	proxyTLS.RootCAs = x509.NewCertPool()
	proxyTLS.RootCAs.AddCert(secure.Certificate())
	defer func() { proxyTLS = &tls.Config{} }()

	direct := Dialer((&net.Dialer{}).DialContext)
	for _, server := range []*httptest.Server{plain, secure} {
		through, _ := url.Parse(server.URL)
		through.User = url.UserPassword("me", "secret")
		conn, err := Dial(context.Background(), through, target, direct)
		if err != nil {
			t.Fatalf("%s: %v", through.Scheme, err)
		}
		_, _ = io.WriteString(conn, "world\n")
		if line, err := bufio.NewReader(conn).ReadString('\n'); line != "hello world\n" {
			t.Errorf("%s: %q, %v", through.Scheme, line, err)
		}
		_ = conn.Close()

		if _, err := Dial(context.Background(), through, "127.0.0.1:1", direct); !errors.Is(err, ErrRefused) {
			t.Errorf("%s, closed port: %v", through.Scheme, err)
		}
		through.User = nil
		if _, err := Dial(context.Background(), through, target, direct); !errors.Is(err, ErrNeedsSignIn) {
			t.Errorf("%s without a name: %v", through.Scheme, err)
		}
	}
}

func TestProxyThatDoesNotAnswer(t *testing.T) {
	closed := Dialer(func(context.Context, string, string) (net.Conn, error) { return nil, errors.New("no way") })
	for _, address := range []string{"http://proxy.example", "https://proxy.example", "socks5://proxy.example"} {
		through, _ := url.Parse(address)
		var op *net.OpError
		if _, err := Dial(context.Background(), through, "files.example:21", closed); !errors.As(err, &op) || op.Op != "proxyconnect" {
			t.Errorf("%s: %v", address, err)
		}
	}
	if _, err := Dial(context.Background(), &url.URL{Scheme: "gopher", Host: "proxy.example"}, "files.example:21", closed); err == nil {
		t.Error("an unknown kind of proxy was accepted")
	}

	silent, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer silent.Close()
	for _, scheme := range []string{"http", "https", "socks5"} {
		ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
		began := time.Now()
		if _, err := Dial(ctx, &url.URL{Scheme: scheme, Host: silent.Addr().String()}, "files.example:21", (&net.Dialer{}).DialContext); err == nil || time.Since(began) > 5*time.Second {
			t.Errorf("%s: %v after %s", scheme, err, time.Since(began))
		}
		cancel()
	}
}
