// Package proxydial opens TCP connections through a proxy, for everything that is not a web request.
package proxydial

import (
	"bufio"
	"context"
	"crypto/tls"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"time"

	"golang.org/x/net/proxy"
)

var (
	ErrNeedsSignIn = errors.New("the proxy requires a user name and password")
	ErrRefused     = errors.New("the proxy refused the connection")
)

// proxyTLS is what the encryption of an HTTPS proxy starts from. Tests replace it.
var proxyTLS = &tls.Config{}

// Dialer is how the proxy itself is reached.
type Dialer func(ctx context.Context, network, address string) (net.Conn, error)

func (d Dialer) Dial(network, address string) (net.Conn, error) {
	return d(context.Background(), network, address)
}

func (d Dialer) DialContext(ctx context.Context, network, address string) (net.Conn, error) {
	return d(ctx, network, address)
}

// Dial connects to address (host:port) through an HTTP, HTTPS or SOCKS5 proxy. The proxy looks up the host. When the proxy
// cannot be reached, the error is a *net.OpError with the Op "proxyconnect", as from net/http.
func Dial(ctx context.Context, through *url.URL, address string, direct Dialer) (net.Conn, error) {
	var unreachable error
	reach := func(ctx context.Context, network, address string) (net.Conn, error) {
		conn, err := direct(ctx, network, address)
		if err != nil {
			unreachable = &net.OpError{Op: "proxyconnect", Net: "tcp", Err: err}
		}
		return conn, err
	}
	conn, err := dial(ctx, through, address, reach)
	if unreachable != nil {
		return nil, unreachable
	}
	return conn, err
}

func dial(ctx context.Context, through *url.URL, address string, direct Dialer) (net.Conn, error) {
	host := through.Host
	if through.Port() == "" {
		port, ok := map[string]string{"http": "80", "https": "443", "socks5": "1080", "socks5h": "1080"}[through.Scheme]
		if !ok {
			return nil, fmt.Errorf("unsupported proxy protocol %q", through.Scheme)
		}
		host = net.JoinHostPort(through.Hostname(), port)
	}
	switch through.Scheme {
	case "socks5", "socks5h":
		var auth *proxy.Auth
		if through.User != nil {
			password, _ := through.User.Password()
			auth = &proxy.Auth{User: through.User.Username(), Password: password}
		}
		socks, err := proxy.SOCKS5("tcp", host, auth, direct)
		if err != nil {
			return nil, err
		}
		return socks.(proxy.ContextDialer).DialContext(ctx, "tcp", address)
	case "http", "https":
	default:
		return nil, fmt.Errorf("unsupported proxy protocol %q", through.Scheme)
	}

	conn, err := direct(ctx, "tcp", host)
	if err != nil {
		return nil, err
	}
	if through.Scheme == "https" {
		config := proxyTLS.Clone()
		config.ServerName = through.Hostname()
		conn = tls.Client(conn, config)
	}
	stop := context.AfterFunc(ctx, func() { _ = conn.SetDeadline(time.Unix(1, 0)) })
	reader, err := connect(conn, through.User, address)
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
	switch response.StatusCode {
	case http.StatusOK:
		return reader, nil
	case http.StatusProxyAuthRequired:
		return nil, ErrNeedsSignIn
	}
	return nil, fmt.Errorf("%w (%s)", ErrRefused, response.Status)
}

// bufferedConn returns first what arrived together with the answer of the proxy.
type bufferedConn struct {
	net.Conn
	reader *bufio.Reader
}

func (c bufferedConn) Read(b []byte) (int, error) { return c.reader.Read(b) }
