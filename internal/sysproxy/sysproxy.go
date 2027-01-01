// Package sysproxy finds the proxy that Windows tells applications to use, so that every connection GoDownloader makes
// itself can work on networks that require one. The download engine uses it.
package sysproxy

import (
	"context"
	"net"
	"net/http"
	"net/url"
	"os"
	"path"
	"strings"
	"sync"
	"time"
)

// systemProxy is the manual proxy configured in Windows Internet Options (WinINet): one proxy for everything or one
// per scheme, plus the bypass list. Automatic configuration (PAC script, WPAD) is evaluated by WinHTTP on Windows
// (sysproxy_windows.go).
type systemProxy struct {
	all, http, https string
	ftp              string
	socks            string // used for a scheme without its own entry
	bypass           []bypassRule
	local            bool // "<local>": bypass host names without a dot
}

// bypassRule is one entry of the bypass list, [scheme://]host[:port]. An empty scheme or port matches any.
type bypassRule struct{ scheme, host, port string }

func parseBypassRule(entry string) bypassRule {
	r := bypassRule{host: entry}
	if scheme, rest, ok := strings.Cut(entry, "://"); ok {
		r.scheme, r.host = scheme, rest
	}
	if host, port, err := net.SplitHostPort(r.host); err == nil {
		r.host, r.port = host, port
	}
	r.host = strings.Trim(r.host, "[]")
	return r
}

func (r bypassRule) matches(u *url.URL, host string) bool {
	port := u.Port()
	if port == "" {
		port = map[string]string{"http": "80", "https": "443", "ftp": "21", "ftps": "990"}[strings.ToLower(u.Scheme)]
	}
	if (r.scheme != "" && !strings.EqualFold(r.scheme, u.Scheme)) || (r.port != "" && r.port != port) {
		return false
	}
	ok, _ := path.Match(r.host, host)
	return ok || r.host == host
}

// Indirections for tests (they must not read or change the user's real proxy configuration).
var (
	automaticProxyFn  = automaticProxy
	readSystemProxyFn = readSystemProxy
)

// Proxy returns the proxy for req (nil: none) and is meant for http.Transport.Proxy: the standard environment variables
// when any is set (explicit configuration wins), else the Windows Internet Options configuration (automatic PAC script
// or WPAD detection first, then the manual proxy). The configuration is read for every request, because a laptop that
// moves to another network gets another one.
func Proxy(req *http.Request) (*url.URL, error) {
	for _, k := range []string{"HTTPS_PROXY", "https_proxy", "HTTP_PROXY", "http_proxy"} {
		if os.Getenv(k) != "" {
			return http.ProxyFromEnvironment(req)
		}
	}
	// An automatic configuration (PAC script / WPAD) decides first; when it cannot be evaluated, the manual proxy
	// applies, as in Windows itself. Windows can take half a minute when the server of the script does not answer, and
	// it cannot be interrupted: a cancelled request does not wait for it.
	type answer struct {
		proxy *url.URL
		err   error
	}
	found := make(chan answer, 1)
	target := *req.URL
	auto, manual := automaticProxyFn, readSystemProxyFn
	go func() {
		if auto := auto(); auto != nil {
			if proxy, ok := auto(&target); ok {
				found <- answer{proxy, nil}
				return
			}
		}
		if manual := manual(); manual != nil {
			proxy, err := manual.proxyFor(&target)
			found <- answer{proxy, err}
			return
		}
		found <- answer{}
	}()
	select {
	case a := <-found:
		return a.proxy, a.err
	case <-req.Context().Done():
		return nil, context.Cause(req.Context())
	}
}

// unreachable holds the proxies (host:port) that could not be reached, and until when others are preferred to them.
var unreachable sync.Map

// Unreachable tells the package that no connection to address (host:port) was possible.
func Unreachable(address string) {
	now := time.Now()
	unreachable.Range(func(k, until any) bool {
		if now.After(until.(time.Time)) {
			unreachable.Delete(k)
		}
		return true
	})
	unreachable.Store(address, now.Add(5*time.Minute))
}

// reachable reports whether a proxy of a PAC answer ("host:port", or with a scheme in front) may be tried.
func reachable(proxy string) bool {
	if _, bare, ok := strings.Cut(proxy, "://"); ok {
		proxy = bare
	}
	if _, _, err := net.SplitHostPort(proxy); err != nil {
		proxy = net.JoinHostPort(proxy, "80")
	}
	until, ok := unreachable.Load(proxy)
	return !ok || time.Now().After(until.(time.Time))
}

// parseWinINetProxy parses the ProxyServer and ProxyOverride registry values. ProxyServer is either "host:port" or
// "http=host:port;https=host:port;…" (SOCKS entries are ignored: WinINet means SOCKS4 there).
func parseWinINetProxy(server, override string) *systemProxy {
	server = strings.TrimSpace(server)
	if server == "" {
		return nil
	}
	p := &systemProxy{}
	if !strings.Contains(server, "=") {
		entries := strings.FieldsFunc(server, func(r rune) bool { return r == ';' || r == ' ' || r == '\t' })
		if len(entries) == 0 {
			return nil
		}
		p.all = entries[0]
	} else {
		for _, part := range strings.Split(server, ";") {
			scheme, addr, ok := strings.Cut(strings.TrimSpace(part), "=")
			if !ok || addr == "" {
				continue
			}
			switch strings.ToLower(scheme) {
			case "http":
				p.http = addr
			case "https":
				p.https = addr
			case "ftp":
				p.ftp = addr
			case "socks":
				p.socks = addr
			}
		}
		if p.http == "" && p.https == "" && p.ftp == "" && p.socks == "" {
			return nil
		}
	}
	for _, entry := range strings.Split(override, ";") {
		entry = strings.ToLower(strings.TrimSpace(entry))
		switch entry {
		case "":
		case "<local>":
			p.local = true
		default:
			p.bypass = append(p.bypass, parseBypassRule(entry))
		}
	}
	return p
}

func (p *systemProxy) proxyFor(u *url.URL) (*url.URL, error) {
	host := strings.ToLower(u.Hostname())
	ip := net.ParseIP(host)
	if p.local && ip == nil && !strings.Contains(host, ".") {
		return nil, nil
	}
	if (ip != nil && ip.IsLoopback()) || host == "localhost" {
		return nil, nil
	}
	for _, rule := range p.bypass {
		if rule.matches(u, host) {
			return nil, nil
		}
	}
	addr := p.all
	if addr == "" {
		switch strings.ToLower(u.Scheme) {
		case "https":
			addr = p.https
		case "ftp", "ftps":
			addr = p.ftp
		default:
			addr = p.http
		}
		if addr == "" && p.socks != "" {
			// Windows does not say which version. SOCKS5 is what net/http can use and what tunnels (SSH, Tor) offer.
			if addr = p.socks; !strings.Contains(addr, "://") {
				addr = "socks5://" + addr
			}
		}
	}
	if addr == "" {
		return nil, nil
	}
	if !strings.Contains(addr, "://") {
		addr = "http://" + addr
	}
	return url.Parse(addr)
}
