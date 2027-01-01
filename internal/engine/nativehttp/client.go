package nativehttp

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"strings"
	"time"

	"downloader/internal/networkpolicy"
	"downloader/internal/sysproxy"
)

const (
	defaultConnectTimeout = 30 * time.Second
	defaultStallTimeout   = 60 * time.Second
	maxRedirects          = 10
)

// systemProxy finds the proxy of the "system" mode. Tests replace it.
var systemProxy = sysproxy.Proxy

// requestSettings is what one transfer needs from the Job's network policy.
type requestSettings struct {
	client       *http.Client
	ftp          *ftpTransport
	userAgent    string
	headers      http.Header
	sensitive    map[string]bool // canonical header names never forwarded to another host on redirect
	stallTimeout time.Duration
}

// newRequestSettings builds the HTTP client for one transfer from its runtime network policy.
func newRequestSettings(runtime *networkpolicy.RuntimePolicy) (*requestSettings, error) {
	p := networkpolicy.JobNetworkPolicy{}
	if runtime != nil {
		p = runtime.Policy
	}
	connect := defaultConnectTimeout
	if p.TimeoutPolicy.ConnectTimeoutSeconds > 0 {
		connect = time.Duration(p.TimeoutPolicy.ConnectTimeoutSeconds) * time.Second
	}
	stall := defaultStallTimeout
	if p.TimeoutPolicy.RequestTimeoutSeconds > 0 {
		stall = time.Duration(p.TimeoutPolicy.RequestTimeoutSeconds) * time.Second
	}

	// HTTP/1.1 only. Over HTTP/2 all requests share one TCP connection, so several connections to a server would in
	// fact be one: no gain where speed is limited per connection, and one lost packet stops every range.
	protocols := new(http.Protocols)
	protocols.SetHTTP1(true)
	dialer := &net.Dialer{Timeout: connect, KeepAlive: 30 * time.Second}
	transport := &http.Transport{
		DialContext: func(ctx context.Context, network, address string) (net.Conn, error) {
			c, err := dialer.DialContext(ctx, network, address)
			if err != nil && ctx.Err() == nil {
				sysproxy.Unreachable(address) // matters only when address is one of several proxies
			}
			return c, err
		},
		TLSHandshakeTimeout:   connect,
		ResponseHeaderTimeout: stall,
		Protocols:             protocols,
		MaxIdleConnsPerHost:   maxConnections,
		IdleConnTimeout:       90 * time.Second,
		// Byte offsets must refer to the file itself, never to a transparently decompressed stream.
		DisableCompression: true,
		OnProxyConnectResponse: func(_ context.Context, _ *url.URL, _ *http.Request, res *http.Response) error {
			switch {
			case res.StatusCode == http.StatusProxyAuthRequired:
				return errProxyNeedsSignIn
			case res.StatusCode != http.StatusOK:
				return fmt.Errorf("%w (%s)", errProxyRefusedRoute, res.Status)
			}
			return nil
		},
	}
	proxy, err := proxyFunc(p.Proxy, runtime)
	if err != nil {
		return nil, err
	}
	transport.Proxy = proxy
	ftp := &ftpTransport{dial: transport.DialContext, proxy: proxy, connectTime: connect, replyTime: stall}
	transport.RegisterProtocol("ftp", ftp)
	transport.RegisterProtocol("ftps", ftp)

	s := &requestSettings{
		ftp:          ftp,
		userAgent:    p.UserAgent,
		headers:      http.Header{},
		sensitive:    map[string]bool{},
		stallTimeout: stall,
	}
	for _, h := range p.HTTPHeaders {
		value := h.Value
		if h.Sensitive && runtime != nil {
			value = runtime.HeaderValues[strings.ToLower(h.Name)]
		}
		if h.Name == "" || value == "" {
			continue
		}
		s.headers.Set(h.Name, value)
		if h.Sensitive {
			s.sensitive[http.CanonicalHeaderKey(h.Name)] = true
		}
	}
	s.client = &http.Client{
		Transport: transport,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= maxRedirects {
				return errTooManyRedirects
			}
			if req.URL.Scheme != "http" && req.URL.Scheme != "https" && !isFTP(req.URL) {
				return errRedirectScheme
			}
			// Sensitive custom headers belong to the original host only (net/http already drops Authorization and
			// Cookie on cross-host redirects, but not arbitrary headers).
			if !sameServer(via[0].URL, req.URL) {
				for name := range s.sensitive {
					req.Header.Del(name)
				}
				if strings.EqualFold(req.URL.Hostname(), via[0].URL.Hostname()) {
					req.Header.Del("Authorization") // net/http looks at the host name only
					req.Header.Del("Cookie")
				}
			} else if user := via[0].URL.User; user != nil && req.URL.User == nil && req.Header.Get("Authorization") == "" {
				password, _ := user.Password()
				req.SetBasicAuth(user.Username(), password)
			}
			return nil
		},
	}
	if s.headers.Get("Cookie") == "" {
		// Some sites set a cookie on the way to the file and send the visitor in circles without it. The jar lives
		// only as long as this transfer. A Cookie header the user configured stays exactly as it is.
		jar, err := cookiejar.New(nil)
		if err != nil {
			return nil, err
		}
		s.client.Jar = jar
	}
	return s, nil
}

// close ends the connections that are kept for further requests.
func (s *requestSettings) close() {
	s.client.CloseIdleConnections()
	s.ftp.close()
}

// sameServer reports whether what the user entered for a may be sent to b: the same origin, or the same host with
// encryption instead of without.
func sameServer(a, b *url.URL) bool {
	port := func(u *url.URL) string {
		if p := u.Port(); p != "" {
			return p
		}
		return map[string]string{"http": "80", "https": "443", "ftp": ftpPort, "ftps": ftpsPort}[u.Scheme]
	}
	if !strings.EqualFold(a.Hostname(), b.Hostname()) {
		return false
	}
	return (a.Scheme == b.Scheme && port(a) == port(b)) || (a.Scheme == "http" && port(a) == "80" && b.Scheme == "https" && port(b) == "443")
}

// doGet sends one GET for a transfer. A ranged request goes to effective (the post-redirect URL recorded with the
// checkpoint) when there is one: links like cdimage.debian.org redirect each request to a different mirror, and
// mirrors can disagree on Last-Modified, which would look like a changed file. When the effective URL no longer
// works (a signed link expired, a mirror dropped the file, the host is unreachable, a web page comes instead of the
// file), the original link is used. Sensitive custom headers are only sent to the original link's host.
func (s *requestSettings) doGet(ctx context.Context, source, effective, byteRange, ifRange string) (*http.Response, error) {
	if byteRange != "" && effective != "" && effective != source {
		resp, err := s.get(ctx, source, effective, byteRange, ifRange)
		if err == nil {
			switch code := resp.StatusCode; {
			case code >= 400 && code < 500 && code != http.StatusRequestTimeout && code != http.StatusRequestedRangeNotSatisfiable && code != http.StatusTooManyRequests,
				code == http.StatusOK && isPageType(resp.Header.Get("Content-Type")):
				resp.Body.Close()
			default:
				return resp, nil
			}
		} else if ctx.Err() != nil {
			return nil, err
		}
	}
	return s.get(ctx, source, source, byteRange, ifRange)
}

func (s *requestSettings) get(ctx context.Context, source, target, byteRange, ifRange string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return nil, err
	}
	from, err := url.Parse(source)
	if err != nil {
		return nil, err
	}
	same := sameServer(from, req.URL)
	for name, values := range s.headers {
		if !same && (s.sensitive[name] || name == "Authorization" || name == "Cookie") {
			continue
		}
		req.Header[name] = values
	}
	if same && from.User != nil && req.URL.User == nil && req.Header.Get("Authorization") == "" {
		password, _ := from.User.Password()
		req.SetBasicAuth(from.User.Username(), password)
	}
	if s.userAgent != "" {
		req.Header.Set("User-Agent", s.userAgent)
	}
	req.Header.Set("Accept-Encoding", "identity")
	if byteRange != "" {
		req.Header.Set("Range", byteRange)
		if ifRange != "" {
			req.Header.Set("If-Range", ifRange)
		}
	}
	return s.client.Do(req)
}

// pcOffline reports whether this PC has no way out to any network. Nothing is sent: connecting a UDP socket only looks
// up the route (to addresses reserved for documentation).
func pcOffline() bool {
	for _, address := range []string{"192.0.2.1:9", "[2001:db8::1]:9"} {
		if c, err := net.Dial("udp", address); err == nil {
			_ = c.Close()
			return false
		}
	}
	return true
}

func proxyFunc(pp networkpolicy.ProxyPolicy, runtime *networkpolicy.RuntimePolicy) (func(*http.Request) (*url.URL, error), error) {
	switch pp.Mode {
	case networkpolicy.ProxyModeDisabled:
		return nil, nil
	case networkpolicy.ProxyModeCustom:
		scheme := string(pp.Protocol)
		if scheme == "" {
			scheme = string(networkpolicy.ProxyProtocolHTTP)
		}
		switch networkpolicy.ProxyProtocol(scheme) {
		case networkpolicy.ProxyProtocolHTTP, networkpolicy.ProxyProtocolHTTPS, networkpolicy.ProxyProtocolSOCKS5:
		default:
			return nil, fmt.Errorf("unsupported proxy protocol %q", scheme)
		}
		if pp.Host == "" || pp.Port <= 0 {
			return nil, errors.New("custom proxy needs a host and port")
		}
		u := &url.URL{Scheme: scheme, Host: pp.Address()}
		if pp.Username != "" {
			password := ""
			if runtime != nil {
				password = runtime.ProxyPassword
			}
			u.User = url.UserPassword(pp.Username, password)
		}
		noProxy := pp.NoProxy
		return func(req *http.Request) (*url.URL, error) {
			if bypassProxy(req.URL.Hostname(), noProxy) {
				return nil, nil
			}
			return u, nil
		}, nil
	default: // system / unset: HTTP(S)_PROXY when set, else the Windows Internet Options proxy
		return systemProxy, nil
	}
}

// bypassProxy reports whether host matches a NoProxy entry ("example.com" also matches its subdomains,
// ".example.com" only subdomains, "*" everything).
func bypassProxy(host string, noProxy []string) bool {
	host = strings.ToLower(strings.TrimSuffix(host, "."))
	for _, entry := range noProxy {
		e := strings.ToLower(strings.TrimSpace(entry))
		switch {
		case e == "":
		case e == "*":
			return true
		case strings.HasPrefix(e, "."):
			if strings.HasSuffix(host, e) {
				return true
			}
		case host == e || strings.HasSuffix(host, "."+e):
			return true
		}
	}
	return false
}
