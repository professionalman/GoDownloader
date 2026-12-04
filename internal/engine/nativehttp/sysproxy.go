package nativehttp

import (
	"net"
	"net/http"
	"net/url"
	"os"
	"path"
	"strings"
)

// systemProxy is the manual proxy configured in Windows Internet Options (WinINet): one proxy for everything or one
// per scheme, plus the bypass list. Automatic configuration (PAC script, WPAD) is evaluated by WinHTTP on Windows
// (sysproxy_windows.go).
type systemProxy struct {
	all, http, https string
	bypass           []string
	local            bool // "<local>": bypass host names without a dot
}

// Indirections for tests (they must not read or change the user's real proxy configuration).
var (
	automaticProxyFn  = automaticProxy
	readSystemProxyFn = readSystemProxy
)

// systemProxyFunc returns the proxy function for the "system" proxy mode: the standard environment variables when
// any is set (explicit configuration wins), else the Windows Internet Options configuration (automatic PAC script or
// WPAD detection first, then the manual proxy), else no proxy.
func systemProxyFunc() func(*http.Request) (*url.URL, error) {
	for _, k := range []string{"HTTPS_PROXY", "https_proxy", "HTTP_PROXY", "http_proxy"} {
		if os.Getenv(k) != "" {
			return http.ProxyFromEnvironment
		}
	}
	auto := automaticProxyFn()
	manual := readSystemProxyFn()
	if auto == nil && manual == nil {
		return http.ProxyFromEnvironment
	}
	return func(req *http.Request) (*url.URL, error) {
		// An automatic configuration (PAC script / WPAD) decides first; when it cannot be evaluated, the manual
		// proxy applies, as in Windows itself.
		if auto != nil {
			if proxy, ok := auto(req.URL); ok {
				return proxy, nil
			}
		}
		if manual != nil {
			return manual.proxyFor(req.URL)
		}
		return nil, nil
	}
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
		p.all = server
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
			}
		}
		if p.http == "" && p.https == "" {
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
			p.bypass = append(p.bypass, entry)
		}
	}
	return p
}

func (p *systemProxy) proxyFor(u *url.URL) (*url.URL, error) {
	host := strings.ToLower(u.Hostname())
	if p.local && !strings.Contains(host, ".") {
		return nil, nil
	}
	if ip := net.ParseIP(host); (ip != nil && ip.IsLoopback()) || host == "localhost" {
		return nil, nil
	}
	for _, pattern := range p.bypass {
		if ok, _ := path.Match(pattern, host); ok || pattern == host {
			return nil, nil
		}
	}
	addr := p.all
	if addr == "" {
		if strings.EqualFold(u.Scheme, "https") {
			addr = p.https
		} else {
			addr = p.http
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
